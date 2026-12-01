// Package main provides interactive pseudo-terminal session management.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/creack/pty"
)

const (
	terminalCols       = 120
	terminalRows       = 40
	maxTerminalSize    = 65535
	defaultOutput      = 1 << 20
	minOutput          = 4 << 10
	maxOutput          = 16 << 20
	maxSessionDuration = 7 * 24 * time.Hour
	defaultRead        = 64 << 10
	maxRead            = 1 << 20
	maxReadTimeout     = time.Minute
	maxReadSettle      = 5 * time.Second
	closeTimeout       = 3 * time.Second
)

// SessionConfig contains the effective settings for a new session.
type SessionConfig struct {
	Cols        int
	Rows        int
	Env         map[string]string
	IdleTimeout time.Duration
	Retention   time.Duration
	OutputLimit int
}

// Session holds an interactive command and its recent output.
type Session struct {
	mu          sync.Mutex
	writeMu     sync.Mutex
	cursorMu    sync.Mutex
	killOnce    sync.Once
	id          string
	cmd         *exec.Cmd
	terminal    *os.File
	done        chan struct{}
	killDone    chan struct{}
	cols        int
	rows        int
	idleTimeout time.Duration
	retention   time.Duration
	outputLimit int
	createdAt   time.Time
	command     string
	args        []string
	cwd         string

	// Protected by Session.mu.
	output       []byte
	base         int64
	endedAt      time.Time
	exitCode     int
	lastActive   time.Time
	lastOutputAt time.Time
	closed       bool
	changed      chan struct{}

	// Protected by cursorMu.
	cursor int64
}

// SessionManager manages pseudo-terminal sessions within the current process.
type SessionManager struct {
	startMu     sync.Mutex
	mu          sync.Mutex
	sessions    map[string]*Session
	idleTimeout time.Duration
	retention   time.Duration
	stop        chan struct{}
}

// NewSessionManager creates a session manager.
func NewSessionManager() *SessionManager {
	m := &SessionManager{
		sessions:    make(map[string]*Session),
		idleTimeout: 30 * time.Minute,
		retention:   10 * time.Minute,
		stop:        make(chan struct{}),
	}
	go m.reapLoop()
	return m
}

func (m *SessionManager) defaultConfig() SessionConfig {
	m.mu.Lock()
	defer m.mu.Unlock()
	return SessionConfig{
		Cols:        terminalCols,
		Rows:        terminalRows,
		IdleTimeout: m.idleTimeout,
		Retention:   m.retention,
		OutputLimit: defaultOutput,
	}
}

// Create starts the given program in a fixed-size pseudo-terminal.
func (m *SessionManager) Create(command string, args []string, cwd string, configs ...SessionConfig) (*Session, error) {
	if strings.TrimSpace(command) == "" {
		return nil, errors.New("command must not be empty")
	}
	var config SessionConfig
	switch len(configs) {
	case 0:
		config = m.defaultConfig()
	case 1:
		config = configs[0]
	default:
		return nil, errors.New("at most one session config is allowed")
	}
	switch {
	case config.Cols < 1 || config.Cols > maxTerminalSize:
		return nil, fmt.Errorf("cols must be between 1 and %d", maxTerminalSize)
	case config.Rows < 1 || config.Rows > maxTerminalSize:
		return nil, fmt.Errorf("rows must be between 1 and %d", maxTerminalSize)
	case config.IdleTimeout < 0 || config.IdleTimeout > maxSessionDuration:
		return nil, fmt.Errorf("idle_timeout_seconds must be between 0 and %d", maxSessionDuration/time.Second)
	case config.Retention < 0 || config.Retention > maxSessionDuration:
		return nil, fmt.Errorf("retention_seconds must be between 0 and %d", maxSessionDuration/time.Second)
	case config.OutputLimit < minOutput || config.OutputLimit > maxOutput:
		return nil, fmt.Errorf("output_limit_bytes must be between %d and %d", minOutput, maxOutput)
	}
	m.startMu.Lock()
	defer m.startMu.Unlock()
	select {
	case <-m.stop:
		return nil, errors.New("session manager is closed")
	default:
	}
	cmd := exec.Command(resolveCommand(command, cwd, config.Env), args...)
	cmd.Args[0] = command
	cmd.Dir = cwd
	cmd.Env = mergedEnvironment(config.Env)
	terminal, err := startTerminal(cmd, uint16(config.Cols), uint16(config.Rows))
	if err != nil {
		return nil, fmt.Errorf("failed to start command in pseudo-terminal: %w", err)
	}
	now := time.Now()
	s := &Session{
		id:          newSessionID(),
		cmd:         cmd,
		terminal:    terminal,
		done:        make(chan struct{}),
		killDone:    make(chan struct{}),
		cols:        config.Cols,
		rows:        config.Rows,
		idleTimeout: config.IdleTimeout,
		retention:   config.Retention,
		outputLimit: config.OutputLimit,
		createdAt:   now,
		command:     command,
		args:        append([]string{}, args...),
		cwd:         cwd,
		exitCode:    -1,
		lastActive:  now,
		changed:     make(chan struct{}),
	}
	m.mu.Lock()
	m.sessions[s.id] = s
	m.mu.Unlock()
	outputDone := make(chan struct{})
	go s.readOutput(outputDone)
	go s.wait(m, outputDone)
	return s, nil
}

func mergedEnvironment(overrides map[string]string) []string {
	env := make(map[string]string)
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			env[key] = value
		}
	}
	for key, value := range overrides {
		env[key] = value
	}
	if _, ok := env["TERM"]; !ok {
		env["TERM"] = "xterm-256color"
	}
	merged := make([]string, 0, len(env))
	for key, value := range env {
		merged = append(merged, key+"="+value)
	}
	sort.Strings(merged)
	return merged
}

func resolveCommand(command, cwd string, env map[string]string) string {
	path, ok := env["PATH"]
	if !ok || strings.ContainsRune(command, filepath.Separator) {
		return command
	}
	if path == "" {
		path = "."
	}
	for _, dir := range filepath.SplitList(path) {
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(cwd, dir)
		}
		candidate, err := filepath.Abs(filepath.Join(dir, command))
		if err != nil {
			continue
		}
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return candidate
		}
	}
	return command
}

func startTerminal(cmd *exec.Cmd, cols, rows uint16) (*os.File, error) {
	master, slave, err := pty.Open()
	if err != nil {
		return nil, err
	}
	defer master.Close()
	defer slave.Close()
	if err := pty.Setsize(master, &pty.Winsize{Cols: cols, Rows: rows}); err != nil {
		return nil, err
	}
	// NewFile must receive a descriptor already set to non-blocking mode so that
	// Close can interrupt pending I/O.
	syscall.ForkLock.RLock()
	fd, err := syscall.Dup(int(master.Fd()))
	if err == nil {
		syscall.CloseOnExec(fd)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, err
	}
	if err := syscall.SetNonblock(fd, true); err != nil {
		_ = syscall.Close(fd)
		return nil, err
	}
	terminal := os.NewFile(uintptr(fd), master.Name())
	if err := terminal.SetReadDeadline(time.Time{}); err != nil {
		_ = terminal.Close()
		return nil, err
	}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := cmd.Start(); err != nil {
		_ = terminal.Close()
		return nil, err
	}
	return terminal, nil
}

// Write writes the input to the pseudo-terminal as-is.
func (m *SessionManager) Write(id, input string) (int, error) {
	s, err := m.get(id)
	if err != nil {
		return 0, err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	select {
	case <-s.done:
		return 0, errors.New("session has ended")
	default:
	}
	n, err := io.WriteString(s.terminal, input)
	if n > 0 {
		s.mu.Lock()
		s.lastActive = time.Now()
		s.mu.Unlock()
	}
	if err != nil {
		return n, fmt.Errorf("failed to write to session: %w", err)
	}
	return n, nil
}

// ReadOptions controls the starting offset, byte limit, and wait budget.
type ReadOptions struct {
	Offset    *int64
	Limit     int
	SinceLast bool
	Timeout   time.Duration
	Settle    time.Duration
}

// Read reads output from an absolute offset or the session's shared cursor.
func (m *SessionManager) Read(ctx context.Context, id string, opts ReadOptions) (map[string]any, error) {
	deadline := time.Now().Add(min(opts.Timeout, maxReadTimeout))
	s, err := m.get(id)
	if err != nil {
		return nil, err
	}
	var requested int64
	useCursor := opts.SinceLast && opts.Offset == nil
	if opts.Offset != nil {
		requested = *opts.Offset
	} else if useCursor {
		if !s.cursorMu.TryLock() {
			return nil, errors.New("another cursor read is in progress for this session")
		}
		defer s.cursorMu.Unlock()
		requested = s.cursor
	}
	if requested < 0 {
		return nil, errors.New("offset must not be negative")
	}
	limit := min(opts.Limit, maxRead)
	if limit <= 0 {
		limit = defaultRead
	}
	settle := min(opts.Settle, maxReadSettle)

	s.mu.Lock()
	// An offset beyond the current end starts at the tail, even when waiting.
	requested = min(requested, s.base+int64(len(s.output)))
	for {
		if err := ctx.Err(); err != nil {
			s.mu.Unlock()
			return nil, err
		}
		end := s.base + int64(len(s.output))
		offset := max(requested, s.base)
		available := s.output[int(offset-s.base):]
		running := s.runningLocked()
		wake := deadline
		if quiet := s.lastOutputAt.Add(settle); len(available) > 0 && settle > 0 && quiet.Before(wake) {
			wake = quiet
		}
		if !running || len(available) >= limit || (len(available) > 0 && settle <= 0) || !time.Now().Before(wake) {
			chunk := available[:min(len(available), limit)]
			if len(chunk) == limit && (len(available) > limit || running) {
				chunk = trimPartialRune(chunk)
			}
			data := string(chunk)
			if err := ctx.Err(); err != nil {
				s.mu.Unlock()
				return nil, err
			}
			next := offset + int64(len(data))
			if len(data) > 0 {
				s.lastActive = time.Now()
			}
			if useCursor {
				s.cursor = next
			}
			result := map[string]any{
				"session_id":    id,
				"output":        data,
				"next_offset":   next,
				"base_offset":   s.base,
				"truncated":     requested < s.base,
				"running":       running,
				"exit_code":     s.exitCode,
				"pending_bytes": end - next,
			}
			s.mu.Unlock()
			return result, nil
		}
		changed := s.changed
		s.mu.Unlock()
		timer := time.NewTimer(time.Until(wake))
		select {
		case <-changed:
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
		timer.Stop()
		s.mu.Lock()
	}
}

func trimPartialRune(chunk []byte) []byte {
	for start := len(chunk) - 1; start >= max(0, len(chunk)-utf8.UTFMax); start-- {
		if utf8.RuneStart(chunk[start]) {
			// If the first rune does not fit, keep the bytes to make progress.
			if start > 0 && !utf8.FullRune(chunk[start:]) {
				return chunk[:start]
			}
			break
		}
	}
	return chunk
}

func (s *Session) runningLocked() bool {
	return !s.closed && s.endedAt.IsZero()
}

// List returns session metadata in creation order, including retained exits.
func (m *SessionManager) List() []map[string]any {
	m.mu.Lock()
	sessions := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.mu.Unlock()
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].createdAt.Before(sessions[j].createdAt)
	})
	result := make([]map[string]any, 0, len(sessions))
	for _, s := range sessions {
		s.mu.Lock()
		result = append(result, map[string]any{
			"session_id":     s.id,
			"command":        s.command,
			"args":           append([]string{}, s.args...),
			"cwd":            s.cwd,
			"cols":           s.cols,
			"rows":           s.rows,
			"running":        s.runningLocked(),
			"exit_code":      s.exitCode,
			"created_at":     s.createdAt.Format(time.RFC3339),
			"last_active":    s.lastActive.Format(time.RFC3339),
			"buffered_bytes": len(s.output),
		})
		s.mu.Unlock()
	}
	return result
}

// Close terminates and removes the session.
func (m *SessionManager) Close(id string) error {
	m.mu.Lock()
	s := m.sessions[id]
	if s != nil {
		s.markClosed()
	}
	m.mu.Unlock()
	if s == nil {
		return fmt.Errorf("session %q not found", id)
	}
	return m.closeSession(s)
}

func (m *SessionManager) closeSession(s *Session) error {
	s.markClosed()
	defer func() {
		m.mu.Lock()
		m.removeLocked(s)
		m.mu.Unlock()
	}()
	select {
	case <-s.done:
		return nil
	default:
	}
	s.kill()
	_ = s.terminal.Close()
	timer := time.NewTimer(closeTimeout)
	defer timer.Stop()
	select {
	case <-s.done:
		return nil
	case <-timer.C:
		return errors.New("timed out waiting for session process to exit")
	}
}

func (m *SessionManager) removeLocked(s *Session) {
	if m.sessions[s.id] == s {
		delete(m.sessions, s.id)
	}
}

func (s *Session) markClosed() {
	s.mu.Lock()
	s.markClosedLocked()
	s.mu.Unlock()
}

func (s *Session) markClosedLocked() {
	if !s.closed {
		s.closed = true
		s.notifyLocked()
	}
}

func (s *Session) notifyLocked() {
	close(s.changed)
	s.changed = make(chan struct{})
}

// CloseAll closes and cleans up all sessions.
func (m *SessionManager) CloseAll() {
	m.startMu.Lock()
	m.mu.Lock()
	select {
	case <-m.stop:
	default:
		close(m.stop)
	}
	sessions := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		s.markClosed()
		sessions = append(sessions, s)
	}
	m.mu.Unlock()
	m.startMu.Unlock()
	m.closeSessions(sessions)
}

func (m *SessionManager) reapLoop() {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-m.stop:
			return
		case now := <-ticker.C:
			m.reap(now)
		}
	}
}

func (m *SessionManager) reap(now time.Time) {
	m.mu.Lock()
	var idle []*Session
	for id, s := range m.sessions {
		s.mu.Lock()
		if !s.endedAt.IsZero() {
			if now.Sub(s.endedAt) >= s.retention {
				s.markClosedLocked()
				delete(m.sessions, id)
			}
		} else if !s.closed && s.idleTimeout > 0 && now.Sub(s.lastActive) >= s.idleTimeout {
			s.markClosedLocked()
			idle = append(idle, s)
		}
		s.mu.Unlock()
	}
	m.mu.Unlock()
	m.closeSessions(idle)
}

func (m *SessionManager) closeSessions(sessions []*Session) {
	var wg sync.WaitGroup
	for _, s := range sessions {
		wg.Go(func() { _ = m.closeSession(s) })
	}
	wg.Wait()
}

func (m *SessionManager) get(id string) (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.sessions[id]
	if s == nil {
		return nil, fmt.Errorf("session %q not found", id)
	}
	return s, nil
}

func (s *Session) readOutput(done chan<- struct{}) {
	defer close(done)
	buffer := make([]byte, 32*1024)
	for {
		n, err := s.terminal.Read(buffer)
		if n > 0 {
			s.mu.Lock()
			s.output = append(s.output, buffer[:n]...)
			if drop := len(s.output) - s.outputLimit; drop > 0 {
				s.output = append(s.output[:0], s.output[drop:]...)
				s.base += int64(drop)
			}
			s.lastOutputAt = time.Now()
			s.notifyLocked()
			s.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

func (s *Session) wait(m *SessionManager, outputDone <-chan struct{}) {
	err := s.cmd.Wait()
	<-s.kill()
	// Drain the output produced before exit, but do not wait for processes that
	// still hold the slave side open.
	_ = s.terminal.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
	<-outputDone
	_ = s.terminal.Close()
	if s.retention == 0 {
		// Keep the end transition and map removal atomic for manager lookups.
		m.mu.Lock()
		defer m.mu.Unlock()
	}
	s.mu.Lock()
	s.endedAt = time.Now()
	if err == nil {
		s.exitCode = 0
	} else {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			s.exitCode = exit.ExitCode()
		}
	}
	close(s.done)
	s.notifyLocked()
	s.mu.Unlock()
	if s.retention == 0 {
		m.removeLocked(s)
	}
}

func (s *Session) kill() <-chan struct{} {
	s.killOnce.Do(func() {
		sid := s.cmd.Process.Pid
		_ = syscall.Kill(-sid, syscall.SIGKILL)
		go func() {
			defer close(s.killDone)
			killSessionMembers(sid)
		}()
	})
	return s.killDone
}

func killSessionMembers(sid int) {
	switch runtime.GOOS {
	case "linux":
		entries, err := os.ReadDir("/proc")
		if err != nil {
			return
		}
		for _, entry := range entries {
			pid, err := strconv.Atoi(entry.Name())
			if err != nil || pid <= 0 || pid == sid {
				continue
			}
			stat, err := os.ReadFile("/proc/" + entry.Name() + "/stat")
			if err == nil && procStatSID(string(stat)) == sid {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	case "darwin":
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		ps := exec.CommandContext(ctx, "ps", "-axo", "pid=")
		ps.WaitDelay = time.Second
		output, err := ps.Output()
		if err != nil {
			return
		}
		// The syscall package on Linux does not export Getsid, so use the Darwin
		// syscall number in this shared source file.
		const darwinSysGetsid = 310
		for _, field := range strings.Fields(string(output)) {
			pid, err := strconv.Atoi(field)
			if err != nil || pid <= 0 || pid == sid {
				continue
			}
			processSID, _, errno := syscall.Syscall(darwinSysGetsid, uintptr(pid), 0, 0)
			if errno == 0 && processSID == uintptr(sid) {
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
	}
}

func procStatSID(stat string) int {
	// comm may contain right parentheses; the fields that follow are state,
	// ppid, pgrp and session.
	end := strings.LastIndexByte(stat, ')')
	if end < 0 {
		return 0
	}
	fields := strings.Fields(stat[end+1:])
	if len(fields) < 4 {
		return 0
	}
	sid, err := strconv.Atoi(fields[3])
	if err != nil {
		return 0
	}
	return sid
}

func newSessionID() string {
	var value [8]byte
	if _, err := rand.Read(value[:]); err != nil {
		return fmt.Sprintf("session-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(value[:])
}
