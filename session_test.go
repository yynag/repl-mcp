package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
)

// TestSessionRoundTrip verifies interactive input, output reading and session close.
func TestSessionRoundTrip(t *testing.T) {
	m := testSessionManager(t)
	s, err := m.Create("/bin/sh", []string{"-c", `read line; printf 'got:%s\n' "$line"`}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = m.Write(s.id, "hello\n"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		result, readErr := m.Read(t.Context(), s.id, ReadOptions{Limit: 4096})
		if readErr != nil {
			t.Fatal(readErr)
		}
		if strings.Contains(result["output"].(string), "got:hello") {
			if err = m.Close(s.id); err != nil {
				t.Fatal(err)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("command output was not read before the deadline")
}

// TestSessionOutputLimit verifies the output buffer is bounded and truncated offsets are reported correctly.
func TestSessionOutputLimit(t *testing.T) {
	m := testSessionManager(t)
	config := m.defaultConfig()
	config.OutputLimit = 4096
	s, err := m.Create("/bin/sh", []string{"-c", `printf '%5000s' 56789`}, "", config)
	if err != nil {
		t.Fatal(err)
	}
	waitForSessionEnd(t, s)
	result, err := m.Read(t.Context(), s.id, ReadOptions{Limit: 3})
	if err != nil || result["output"] != "   " || result["base_offset"] != int64(904) || result["next_offset"] != int64(907) || result["pending_bytes"] != int64(4093) || result["truncated"] != true {
		t.Fatalf("unexpected truncated read result: %v, %v", result, err)
	}
	offset := int64(4995)
	result, err = m.Read(t.Context(), s.id, ReadOptions{Offset: &offset, Limit: 3})
	if err != nil || result["output"] != "567" || result["next_offset"] != int64(4998) || result["pending_bytes"] != int64(2) || result["truncated"] != false {
		t.Fatalf("unexpected read within retained output: %v, %v", result, err)
	}
	offset = 6000
	result, err = m.Read(t.Context(), s.id, ReadOptions{Offset: &offset})
	if err != nil || result["output"] != "" || result["next_offset"] != int64(5000) || result["pending_bytes"] != int64(0) || result["truncated"] != false {
		t.Fatalf("unexpected read past the retained output: %v, %v", result, err)
	}
}

func TestSessionConfig(t *testing.T) {
	t.Setenv("TERM", "")
	if err := os.Unsetenv("TERM"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REPL_MCP_TEST_OVERRIDE", "parent")
	t.Setenv("REPL_MCP_TEST_INHERITED", "inherited")
	m := testSessionManager(t)
	created, err := runTool(t.Context(), m, "create_session", map[string]any{
		"command": "/bin/sh",
		"args":    []string{"-c", `stty size; printf 'term:%s override:%s inherited:%s' "$TERM" "$REPL_MCP_TEST_OVERRIDE" "$REPL_MCP_TEST_INHERITED"`},
		"cols":    101, "rows": 27, "idle_timeout_seconds": 0, "output_limit_bytes": 4096,
		"env": map[string]string{"REPL_MCP_TEST_OVERRIDE": "child"},
	})
	if err != nil {
		t.Fatal(err)
	}
	settings := created.(map[string]any)
	if settings["cols"] != 101 || settings["rows"] != 27 || settings["idle_timeout_seconds"] != 0 || settings["retention_seconds"] != 600 || settings["output_limit_bytes"] != 4096 {
		t.Fatalf("unexpected create result: %v", settings)
	}
	s, err := m.get(settings["session_id"].(string))
	if err != nil {
		t.Fatal(err)
	}
	waitForSessionEnd(t, s)
	if !slices.IsSorted(s.cmd.Env) {
		t.Fatal("command environment is not sorted")
	}
	result, err := m.Read(t.Context(), s.id, ReadOptions{})
	if err != nil || strings.ReplaceAll(result["output"].(string), "\r\n", "\n") != "27 101\nterm:xterm-256color override:child inherited:inherited" || result["exit_code"] != 0 {
		t.Fatalf("unexpected terminal size or environment: %v, %v", result, err)
	}
}

func TestSessionCustomPATH(t *testing.T) {
	const command = "repl-mcp-test-command"
	first, cwd := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(first, command), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(cwd, command)
	if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf '%s' \"$TERM\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TERM", "parent-term")
	m := testSessionManager(t)
	config := m.defaultConfig()
	config.Env = map[string]string{"PATH": first + string(os.PathListSeparator) + ".", "TERM": "child-term"}
	s, err := m.Create(command, nil, cwd, config)
	if err != nil {
		t.Fatal(err)
	}
	waitForSessionEnd(t, s)
	result, err := m.Read(t.Context(), s.id, ReadOptions{})
	if err != nil || result["output"] != "child-term" || s.cmd.Path != path {
		t.Fatalf("custom PATH did not resolve %q: path=%q, result=%v, %v", command, s.cmd.Path, result, err)
	}
}

// TestSessionErrors verifies that an empty command, an invalid offset and a missing session return errors.
func TestSessionErrors(t *testing.T) {
	m := testSessionManager(t)
	if _, err := m.Create("", nil, ""); err == nil {
		t.Fatal("empty command should return an error")
	}
	if _, err := m.Read(t.Context(), "missing", ReadOptions{Limit: 1}); err == nil {
		t.Fatal("missing session should return an error")
	}
	s := createTestSession(t, m, "/bin/cat")
	offset := int64(-1)
	if _, err := m.Read(t.Context(), s.id, ReadOptions{Offset: &offset, Limit: 1}); err == nil {
		t.Fatal("negative offset should return an error")
	}
}

func TestReadWaitsForOutput(t *testing.T) {
	m := testSessionManager(t)
	s := createReadySession(t, m, `IFS= read -r line; printf '%s' "$line"; exec /bin/cat`)
	reading := startCursorRead(t, t.Context(), m, s, ReadOptions{Timeout: 3 * time.Second})
	if _, err := m.Write(s.id, "hello\n"); err != nil {
		t.Fatal(err)
	}
	got := waitForRead(t, reading)
	if got.err != nil || got.result["output"] != "hello" || got.result["running"] != true || got.result["next_offset"] != int64(10) {
		t.Fatalf("unexpected blocking read: %v, %v", got.result, got.err)
	}
}

func TestReadTimeout(t *testing.T) {
	m := testSessionManager(t)
	s := createTestSession(t, m, "/bin/cat")
	const timeout = 60 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	start := time.Now()
	result, err := m.Read(ctx, s.id, ReadOptions{Timeout: timeout})
	if err != nil || result["output"] != "" || result["running"] != true || result["pending_bytes"] != int64(0) {
		t.Fatalf("unexpected result at timeout: %v, %v", result, err)
	}
	if elapsed := time.Since(start); elapsed < timeout {
		t.Fatalf("empty read returned after %v, want at least %v", elapsed, timeout)
	}
	s.mu.Lock()
	lastActive := s.lastActive
	s.mu.Unlock()
	if !lastActive.Equal(s.createdAt) {
		t.Fatal("an empty blocking read updated last activity")
	}
}

func TestReadSettle(t *testing.T) {
	m := testSessionManager(t)
	s := createReadySession(t, m, `while IFS= read -r line; do printf '%s' "$line"; done`)
	const settle = 250 * time.Millisecond
	reading := startCursorRead(t, t.Context(), m, s, ReadOptions{Timeout: 3 * time.Second, Settle: settle})
	if _, err := m.Write(s.id, "first\n"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, "first output chunk was not received", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return string(s.output) == "readyfirst"
	})
	if _, err := m.Write(s.id, "second\n"); err != nil {
		t.Fatal(err)
	}
	got := waitForRead(t, reading)
	if got.err != nil || got.result["output"] != "firstsecond" || got.result["running"] != true {
		t.Fatalf("settled read did not aggregate both chunks: %v, %v", got.result, got.err)
	}
	s.mu.Lock()
	quiet := time.Since(s.lastOutputAt)
	s.mu.Unlock()
	if quiet < settle {
		t.Fatalf("read returned after %v of silence, want at least %v", quiet, settle)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for _, timeout := range []time.Duration{60 * time.Millisecond, 0} {
		result, err := m.Read(ctx, s.id, ReadOptions{Timeout: timeout, Settle: 5 * time.Second})
		if err != nil || result["output"] != "readyfirstsecond" {
			t.Fatalf("settle exceeded timeout budget %v: %v, %v", timeout, result, err)
		}
	}
}

func TestReadCursor(t *testing.T) {
	m := testSessionManager(t)
	s := createTestSession(t, m, "/bin/sh", "-c", "printf abcdef")
	waitForSessionEnd(t, s)
	offset := int64(4)
	for _, tt := range []struct {
		opts ReadOptions
		want string
		next int64
	}{
		{ReadOptions{SinceLast: true, Limit: 2}, "ab", 2},
		{ReadOptions{SinceLast: true, Offset: &offset, Limit: 1}, "e", 5},
		{ReadOptions{SinceLast: true, Limit: 2}, "cd", 4},
		{ReadOptions{}, "abcdef", 6},
		{ReadOptions{SinceLast: true}, "ef", 6},
		{ReadOptions{SinceLast: true}, "", 6},
	} {
		got, err := m.Read(t.Context(), s.id, tt.opts)
		if err != nil || got["output"] != tt.want || got["next_offset"] != tt.next || got["pending_bytes"] != 6-tt.next {
			t.Fatalf("expected %q at offset %d, got %v, %v", tt.want, tt.next, got, err)
		}
	}
}

func TestConcurrentCursorReadAndCancellation(t *testing.T) {
	m := testSessionManager(t)
	s := createReadySession(t, m, `IFS= read -r line; printf after; exec /bin/cat`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reading := startCursorRead(t, ctx, m, s, ReadOptions{Timeout: 10 * time.Second, Settle: 5 * time.Second})
	if _, err := m.Read(t.Context(), s.id, ReadOptions{SinceLast: true}); err == nil || err.Error() != "another cursor read is in progress for this session" {
		t.Fatalf("did not reject concurrent cursor read: %v", err)
	}
	offset := int64(0)
	result, err := m.Read(t.Context(), s.id, ReadOptions{SinceLast: true, Offset: &offset})
	if err != nil || result["output"] != "ready" {
		t.Fatalf("an explicit offset did not bypass the cursor lock: %v, %v", result, err)
	}
	if _, err := m.Write(s.id, "go\n"); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, "output did not arrive before cancellation", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return string(s.output) == "readyafter"
	})
	cancel()
	got := waitForRead(t, reading)
	if !errors.Is(got.err, context.Canceled) {
		t.Fatalf("expected context cancellation, got %v, %v", got.result, got.err)
	}
	result, err = m.Read(t.Context(), s.id, ReadOptions{SinceLast: true})
	if err != nil || result["output"] != "after" || result["next_offset"] != int64(10) {
		t.Fatalf("cancellation moved the cursor: %v, %v", result, err)
	}
}

func TestReadUTF8Boundary(t *testing.T) {
	for _, tt := range []struct {
		name    string
		output  string
		limit   int
		running bool
		want    string
	}{
		{"split_rune", "\u4f60\u597d!", 4, false, "\u4f60"},
		{"small_limit", "\u4f60!", 1, false, "\xe4"},
		{"at_running_tail", "x\xe4\xbd", 3, true, "x"},
		{"at_ended_tail", "x\xe4\xbd", 3, false, "x\xe4\xbd"},
		{"below_limit", "x\xe4\xbd", 4, true, "x\xe4\xbd"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := &Session{id: "test", output: []byte(tt.output)}
			if !tt.running {
				s.endedAt = time.Now()
			}
			m := &SessionManager{sessions: map[string]*Session{s.id: s}}
			result, err := m.Read(t.Context(), s.id, ReadOptions{Limit: tt.limit})
			if err != nil || result["output"] != tt.want || result["next_offset"] != int64(len(tt.want)) || result["pending_bytes"] != int64(len(tt.output)-len(tt.want)) {
				t.Fatalf("expected %q, got %v, %v", tt.want, result, err)
			}
		})
	}
}

func TestReadByteLimits(t *testing.T) {
	s := &Session{id: "test", output: make([]byte, maxRead+1)}
	m := &SessionManager{sessions: map[string]*Session{s.id: s}}
	for _, tt := range []struct{ limit, want int }{{0, defaultRead}, {128 << 10, 128 << 10}, {maxRead + 1, maxRead}} {
		result, err := m.Read(t.Context(), s.id, ReadOptions{Limit: tt.limit})
		if err != nil || result["next_offset"] != int64(tt.want) {
			t.Fatalf("read limit %d: want next_offset %d, got %v, %v", tt.limit, tt.want, result["next_offset"], err)
		}
	}
}

func TestCloseKillsBackgroundJob(t *testing.T) {
	m := testSessionManager(t)
	s, pid := startBackgroundJob(t, m)
	if err := m.Close(s.id); err != nil {
		t.Fatal(err)
	}
	waitForProcessGone(t, pid)
}

func TestNaturalExitKillsBackgroundJob(t *testing.T) {
	m := testSessionManager(t)
	m.mu.Lock()
	m.retention = 20 * time.Millisecond
	m.mu.Unlock()
	s, pid := startBackgroundJob(t, m)
	if _, err := m.Write(s.id, "disown\nexit 7\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.done:
	case <-time.After(3 * time.Second):
		t.Fatal("session with a leftover process did not end")
	}
	waitForProcessGone(t, pid)
	result, err := m.Read(t.Context(), s.id, ReadOptions{Limit: 4096})
	if err != nil || result["running"] != false || result["exit_code"] != 7 {
		t.Fatalf("unexpected exit status: %v, %v", result, err)
	}

	expires := s.endedAt.Add(s.retention)
	m.reap(expires.Add(-time.Nanosecond))
	if _, err := m.Read(t.Context(), s.id, ReadOptions{Limit: 4096}); err != nil {
		t.Fatalf("read failed within the retention period: %v", err)
	}
	m.reap(expires)
	if _, err := m.Read(t.Context(), s.id, ReadOptions{Limit: 4096}); err == nil {
		t.Fatal("session was not removed after the retention period ended")
	}
}

func TestBlockedWriteDoesNotBlockReadOrClose(t *testing.T) {
	m := testSessionManager(t)
	s := createTestSession(t, m, "/bin/sh", "-c", `stty raw -echo || exit 1; while :; do printf 'tick\n'; sleep 0.02; done`)
	t.Cleanup(func() { _ = s.cmd.Process.Kill() })
	var offset int64
	waitForCondition(t, "initial output was not read", func() bool {
		result, err := m.Read(t.Context(), s.id, ReadOptions{Limit: 4096})
		if err != nil {
			t.Fatal(err)
		}
		offset = result["next_offset"].(int64)
		return strings.Contains(result["output"].(string), "tick\n")
	})
	writeResult := make(chan error, 1)
	go func() {
		_, err := m.Write(s.id, strings.Repeat("x", 2*defaultOutput))
		writeResult <- err
	}()
	waitForCondition(t, "write did not block due to terminal backpressure", func() bool {
		if s.writeMu.TryLock() {
			s.writeMu.Unlock()
			return false
		}
		return true
	})
	readResult := make(chan error, 1)
	go func() {
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			result, err := m.Read(t.Context(), s.id, ReadOptions{Offset: &offset, Limit: 4096})
			if err != nil || strings.Contains(result["output"].(string), "tick\n") {
				readResult <- err
				return
			}
		}
		readResult <- errors.New("no new output was read while the write was blocked")
	}()
	select {
	case err := <-readResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("read was stuck behind the blocked write")
	}
	select {
	case err := <-writeResult:
		t.Fatalf("write returned before close: %v", err)
	default:
	}
	closeResult := make(chan error, 1)
	go func() { closeResult <- m.Close(s.id) }()
	select {
	case err := <-closeResult:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("close was stuck behind the blocked write")
	}
	select {
	case err := <-writeResult:
		if err == nil {
			t.Fatal("close should interrupt the write")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("close did not wake the write")
	}
}

func TestEmptyReadPollsDoNotPreventIdleReap(t *testing.T) {
	m := testSessionManager(t)
	const idleTimeout = 50 * time.Millisecond
	m.mu.Lock()
	m.idleTimeout = idleTimeout
	m.mu.Unlock()
	s := createTestSession(t, m, "/bin/cat")
	deadline := time.Now().Add(idleTimeout)
	for {
		now := time.Now()
		result, err := m.Read(t.Context(), s.id, ReadOptions{Limit: 4096})
		if err != nil || result["output"] != "" || result["running"] != true {
			t.Fatalf("expected no output from a running session, got %v, %v", result, err)
		}
		if !now.Before(deadline) {
			// Trigger reaping directly instead of waiting for the production tick.
			m.reap(now)
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, err := m.get(s.id); err == nil {
		t.Fatal("repeated empty reads should not prevent idle session reaping")
	}
	select {
	case <-s.done:
	default:
		t.Fatal("process is still running after the idle session was removed")
	}
}

func TestSessionIORefreshesIdleTimeout(t *testing.T) {
	const idleTimeout = 50 * time.Millisecond
	for _, name := range []string{"read", "write", "empty_write"} {
		t.Run(name, func(t *testing.T) {
			m := testSessionManager(t)
			m.mu.Lock()
			m.idleTimeout = idleTimeout
			m.mu.Unlock()
			s := createTestSession(t, m, "/bin/sh", "-c", `printf ready; exec /bin/cat`)
			if name == "read" {
				waitForCondition(t, "test output was not received", func() bool {
					s.mu.Lock()
					defer s.mu.Unlock()
					return string(s.output) == "ready"
				})
			}
			now := time.Now()
			s.mu.Lock()
			s.lastActive = now.Add(-idleTimeout)
			s.mu.Unlock()
			switch name {
			case "read":
				result, err := m.Read(t.Context(), s.id, ReadOptions{Limit: 4096})
				if err != nil || result["output"] != "ready" {
					t.Fatalf("expected output, got %v, %v", result, err)
				}
			case "write", "empty_write":
				input := ""
				if name == "write" {
					input = "hello\n"
				}
				if n, err := m.Write(s.id, input); err != nil || n != len(input) {
					t.Fatalf("expected to write %d bytes, wrote %d: %v", len(input), n, err)
				}
			}
			m.reap(now.Add(idleTimeout / 2))
			_, err := m.get(s.id)
			if name == "empty_write" {
				if err == nil {
					t.Fatal("zero-byte writes should not prevent idle session reaping")
				}
			} else if err != nil {
				t.Fatalf("session with real reads or writes was reaped early: %v", err)
			}
		})
	}
}

func TestPerSessionIdleTimeout(t *testing.T) {
	m := testSessionManager(t)
	defaultSession := createTestSession(t, m, "/bin/cat")
	config := m.defaultConfig()
	config.IdleTimeout = 50 * time.Millisecond
	short, err := m.Create("/bin/cat", nil, "", config)
	if err != nil {
		t.Fatal(err)
	}
	config.IdleTimeout = 0
	disabled, err := m.Create("/bin/cat", nil, "", config)
	if err != nil {
		t.Fatal(err)
	}
	reading := startCursorRead(t, t.Context(), m, short, ReadOptions{Timeout: 10 * time.Second})
	m.reap(short.createdAt.Add(short.idleTimeout))
	got := waitForRead(t, reading)
	if got.err != nil || got.result["running"] != false {
		t.Fatalf("idle reap did not wake the read: %v, %v", got.result, got.err)
	}
	if _, err := m.get(short.id); err == nil {
		t.Fatal("short idle timeout was not applied")
	}
	if _, err := m.get(defaultSession.id); err != nil {
		t.Fatalf("default idle timeout was overridden for other sessions: %v", err)
	}
	m.reap(disabled.createdAt.Add(time.Hour))
	if _, err := m.get(defaultSession.id); err == nil {
		t.Fatal("session with default idle timeout was not reaped")
	}
	if _, err := m.get(disabled.id); err != nil {
		t.Fatalf("session with idle reaping disabled was removed: %v", err)
	}
}

func TestZeroRetentionRemovesSessionAfterOutputDrain(t *testing.T) {
	m := testSessionManager(t)
	config := m.defaultConfig()
	config.Retention = 0
	s := createReadySession(t, m, `IFS= read -r line; printf tail; exit 7`, config)
	reading := startCursorRead(t, t.Context(), m, s, ReadOptions{Timeout: 10 * time.Second, Settle: 5 * time.Second})
	if _, err := m.Write(s.id, "exit\n"); err != nil {
		t.Fatal(err)
	}
	waitForSessionEnd(t, s)
	if _, err := m.get(s.id); err == nil {
		t.Fatal("session was retained after exit with retention disabled")
	}
	got := waitForRead(t, reading)
	if got.err != nil || got.result["output"] != "tail" || got.result["running"] != false || got.result["exit_code"] != 7 {
		t.Fatalf("blocked read did not see the final output and exit status: %v, %v", got.result, got.err)
	}
}

func TestCloseTimeoutRemovesSession(t *testing.T) {
	m := testSessionManager(t)
	cmd := exec.Command("/bin/cat")
	terminal, err := startTerminal(cmd, terminalCols, terminalRows)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = terminal.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	s := &Session{
		id: "timeout", cmd: cmd, terminal: terminal, done: make(chan struct{}),
		killDone: make(chan struct{}), changed: make(chan struct{}), lastActive: time.Now(),
	}
	m.mu.Lock()
	m.sessions[s.id] = s
	m.mu.Unlock()
	reading := startCursorRead(t, t.Context(), m, s, ReadOptions{Timeout: 10 * time.Second})
	closed := make(chan error, 1)
	go func() { closed <- m.Close(s.id) }()
	select {
	case got := <-reading:
		if got.err != nil || got.result["running"] != false || got.result["output"] != "" {
			t.Fatalf("close did not end the blocked read: %v, %v", got.result, got.err)
		}
	case <-time.After(time.Second):
		t.Fatal("close did not wake the blocked read before its own timeout")
	}
	select {
	case err := <-closed:
		if err == nil || !strings.Contains(err.Error(), "timed out") {
			t.Fatalf("did not get a close timeout error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("close did not return after its timeout")
	}
	if _, err := terminal.WriteString("test"); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("terminal is still open after the close timeout: %v", err)
	}
	if _, err := m.get(s.id); err == nil {
		t.Fatal("session was not removed after the close timeout")
	}
}

func TestListSessions(t *testing.T) {
	m := testSessionManager(t)
	cwd := t.TempDir()
	args := []string{"-c", "printf done; exit 7"}
	config := m.defaultConfig()
	config.Cols, config.Rows = 81, 25
	ended, err := m.Create("/bin/sh", args, cwd, config)
	if err != nil {
		t.Fatal(err)
	}
	waitForSessionEnd(t, ended)
	running := createTestSession(t, m, "/bin/cat")
	result, err := runTool(t.Context(), m, "list_sessions", nil)
	if err != nil {
		t.Fatal(err)
	}
	list := result.(map[string]any)
	sessions := list["sessions"].([]map[string]any)
	if list["count"] != 2 || len(sessions) != 2 {
		t.Fatalf("unexpected session list: %v", list)
	}
	first := sessions[0]
	if first["session_id"] != ended.id || first["running"] != false || first["exit_code"] != 7 || first["buffered_bytes"] != 4 {
		t.Fatalf("exited session should appear first with its buffered output: %v", first)
	}
	if first["command"] != "/bin/sh" || !slices.Equal(first["args"].([]string), args) || first["cwd"] != cwd || first["cols"] != 81 || first["rows"] != 25 {
		t.Fatalf("unexpected session metadata: %v", first)
	}
	second := sessions[1]
	if second["session_id"] != running.id || second["running"] != true || second["exit_code"] != -1 || second["buffered_bytes"] != 0 {
		t.Fatalf("unexpected running session: %v", second)
	}
	for _, session := range sessions {
		for _, key := range []string{"created_at", "last_active"} {
			if _, err := time.Parse(time.RFC3339, session[key].(string)); err != nil {
				t.Fatalf("invalid timestamp for %s: %v", key, err)
			}
		}
	}
}

func TestMCPServerTools(t *testing.T) {
	m := testSessionManager(t)
	server := NewMCPServer(m)
	initialize := []byte(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"test","version":"1"}}}`)
	response := server.HandleMessage(t.Context(), initialize)
	if init, ok := response.(mcp.JSONRPCResponse); ok {
		result, ok := init.Result.(mcp.InitializeResult)
		if !ok || result.Instructions != serverInstructions || result.ServerInfo.Version != "1.1.0" {
			t.Fatalf("unexpected initialize response: %+v", response)
		}
	} else {
		t.Fatalf("initialize failed: %+v", response)
	}
	for name, hint := range map[string]string{
		"create_session": "Reuse an existing session",
		"list_sessions":  "find sessions to reuse or close",
		"close_session":  "Close sessions promptly",
	} {
		tool := server.GetTool(name)
		if tool == nil || !strings.Contains(tool.Tool.Description, hint) {
			t.Fatalf("missing session hygiene guidance for %s", name)
		}
	}

	call := func(name string, args map[string]any) *mcp.CallToolResult {
		t.Helper()
		params := map[string]any{"name": name}
		if args != nil {
			params["arguments"] = args
		}
		msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/call", "params": params})
		if err != nil {
			t.Fatal(err)
		}
		response := server.HandleMessage(t.Context(), msg)
		if reply, ok := response.(mcp.JSONRPCResponse); ok {
			if result, ok := reply.Result.(*mcp.CallToolResult); ok {
				return result
			}
		}
		t.Fatalf("unexpected response to %s: %+v", name, response)
		return nil
	}
	if listed := call("list_sessions", nil); listed.IsError || !strings.Contains(listed.Content[0].(mcp.TextContent).Text, `"sessions": []`) {
		t.Fatalf("list_sessions did not return an empty array: %+v", listed)
	}
	created := call("create_session", map[string]any{"command": "/bin/cat", "idle_timeout_seconds": 0, "retention_seconds": 0})
	if created.IsError {
		t.Fatalf("explicit zero session timeouts should be accepted: %+v", created)
	}
	var settings map[string]any
	if err := json.Unmarshal([]byte(created.Content[0].(mcp.TextContent).Text), &settings); err != nil {
		t.Fatal(err)
	}
	if settings["cols"] != float64(120) || settings["rows"] != float64(40) || settings["output_limit_bytes"] != float64(1048576) || settings["idle_timeout_seconds"] != float64(0) || settings["retention_seconds"] != float64(0) {
		t.Fatalf("unexpected effective session settings: %v", settings)
	}
	id := settings["session_id"].(string)
	if result := call("read", map[string]any{"session_id": id, "max_bytes": 1048576, "since_last": true, "timeout_ms": 0, "settle_ms": 0}); result.IsError {
		t.Fatalf("legal read arguments were rejected: %+v", result)
	}
	for key, value := range map[string]int{"max_bytes": 1048577, "timeout_ms": 60001, "settle_ms": 5001} {
		if result := call("read", map[string]any{"session_id": id, key: value}); !result.IsError {
			t.Fatalf("read accepted %s=%d", key, value)
		}
	}
}

func TestProcStatSID(t *testing.T) {
	if got := procStatSID("123 (name with ) and spaces)) S 7 88 543 0"); got != 543 {
		t.Fatalf("SID = %d, want 543", got)
	}
}

func testSessionManager(t *testing.T) *SessionManager {
	t.Helper()
	m := NewSessionManager()
	t.Cleanup(m.CloseAll)
	return m
}

func createTestSession(t *testing.T, m *SessionManager, command string, args ...string) *Session {
	t.Helper()
	s, err := m.Create(command, args, "")
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func createReadySession(t *testing.T, m *SessionManager, script string, configs ...SessionConfig) *Session {
	t.Helper()
	s, err := m.Create("/bin/sh", []string{"-c", `stty -echo || exit 1; printf ready; ` + script}, "", configs...)
	if err != nil {
		t.Fatal(err)
	}
	result, err := m.Read(t.Context(), s.id, ReadOptions{SinceLast: true, Limit: len("ready"), Timeout: 3 * time.Second})
	if err != nil || result["output"] != "ready" {
		t.Fatalf("session did not become ready: %v, %v", result, err)
	}
	return s
}

type readOutcome struct {
	result map[string]any
	err    error
}

func startCursorRead(t *testing.T, ctx context.Context, m *SessionManager, s *Session, opts ReadOptions) <-chan readOutcome {
	t.Helper()
	opts.SinceLast = true
	reading := make(chan readOutcome, 1)
	go func() {
		result, err := m.Read(ctx, s.id, opts)
		reading <- readOutcome{result: result, err: err}
	}()
	waitForCondition(t, "cursor read did not start waiting", func() bool {
		if s.cursorMu.TryLock() {
			s.cursorMu.Unlock()
			return false
		}
		return true
	})
	return reading
}

func waitForRead(t *testing.T, reading <-chan readOutcome) readOutcome {
	t.Helper()
	select {
	case got := <-reading:
		return got
	case <-time.After(3 * time.Second):
		t.Fatal("blocked read did not return")
		return readOutcome{}
	}
}

func waitForSessionEnd(t *testing.T, s *Session) {
	t.Helper()
	select {
	case <-s.done:
	case <-time.After(3 * time.Second):
		t.Fatal("session did not end")
	}
}

func startBackgroundJob(t *testing.T, m *SessionManager) (*Session, int) {
	t.Helper()
	s := createTestSession(t, m, "/bin/bash", "--noprofile", "--norc", "-i")
	if _, err := m.Write(s.id, "set +H\nsleep 300 & printf 'child:%s\\n' \"$!\"\n"); err != nil {
		t.Fatal(err)
	}
	var pid int
	waitForCondition(t, "background process PID was not read", func() bool {
		result, err := m.Read(t.Context(), s.id, ReadOptions{Limit: 4096})
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(result["output"].(string), "\n")
		for _, line := range lines[:len(lines)-1] {
			if value, ok := strings.CutPrefix(strings.TrimSpace(line), "child:"); ok {
				pid, err = strconv.Atoi(value)
				return err == nil && pid > 0
			}
		}
		return false
	})
	t.Cleanup(func() {
		if t.Failed() && syscall.Kill(pid, 0) == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	if pgid, err := syscall.Getpgid(pid); err != nil || pgid != pid || pgid == s.cmd.Process.Pid {
		t.Fatalf("background process %d did not enter its own process group: pgid=%d, %v", pid, pgid, err)
	}
	return s, pid
}

func waitForProcessGone(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		err := syscall.Kill(pid, 0)
		if errors.Is(err, syscall.ESRCH) {
			return
		}
		if err != nil {
			t.Fatalf("cannot inspect process %d: %v", pid, err)
		}
	}
	t.Fatalf("process %d still exists, want syscall.Kill(pid, 0) to return ESRCH", pid)
}

func waitForCondition(t *testing.T, failure string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if condition() {
			return
		}
	}
	t.Fatal(failure)
}
