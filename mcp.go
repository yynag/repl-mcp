package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

// version is the server version reported to MCP clients.
var version = "1.1.0"

const serverInstructions = "repl-mcp runs interactive PTY sessions. Keep the number of open sessions small. " +
	"Reuse a running session when possible. Call list_sessions to find sessions. " +
	"Close sessions you no longer need before creating new ones. Idle sessions are reaped after their idle timeout."

type toolDefinition struct {
	name        string
	description string
	schema      string
}

type toolArguments struct {
	Command            string            `json:"command"`
	Args               []string          `json:"args"`
	Cwd                string            `json:"cwd"`
	Cols               *int              `json:"cols"`
	Rows               *int              `json:"rows"`
	Env                map[string]string `json:"env"`
	IdleTimeoutSeconds *int              `json:"idle_timeout_seconds"`
	RetentionSeconds   *int              `json:"retention_seconds"`
	OutputLimitBytes   *int              `json:"output_limit_bytes"`
	SessionID          string            `json:"session_id"`
	Input              string            `json:"input"`
	Offset             *int64            `json:"offset"`
	MaxBytes           *int              `json:"max_bytes"`
	SinceLast          bool              `json:"since_last"`
	TimeoutMS          *int              `json:"timeout_ms"`
	SettleMS           *int              `json:"settle_ms"`
}

// Tool descriptions are written in English and kept concise.
var toolDefinitions = []toolDefinition{
	{"create_session", "Start a command in an interactive PTY session. Reuse an existing session when possible and close sessions you no longer need before creating a new one.", `{
		"type":"object",
		"properties":{
			"command":{"type":"string","minLength":1},
			"args":{"type":"array","items":{"type":"string"}},
			"cwd":{"type":"string"},
			"cols":{"type":"integer","minimum":1,"maximum":65535,"default":120},
			"rows":{"type":"integer","minimum":1,"maximum":65535,"default":40},
			"env":{"type":"object","additionalProperties":{"type":"string"}},
			"idle_timeout_seconds":{"type":"integer","minimum":0,"maximum":604800,"default":1800,"description":"Set to 0 to disable idle reaping."},
			"retention_seconds":{"type":"integer","minimum":0,"maximum":604800,"default":600,"description":"Set to 0 to remove the session as soon as its final output has been drained."},
			"output_limit_bytes":{"type":"integer","minimum":4096,"maximum":16777216,"default":1048576}
		},
		"required":["command"],
		"additionalProperties":false
	}`},
	{"write", "Write input to a PTY session.", `{"type":"object","properties":{"session_id":{"type":"string","minLength":1},"input":{"type":"string"}},"required":["session_id","input"],"additionalProperties":false}`},
	{"read", "Read buffered PTY output from a byte offset or a shared cursor, optionally waiting for output.", `{
		"type":"object",
		"properties":{
			"session_id":{"type":"string","minLength":1},
			"offset":{"type":"integer","minimum":0,"description":"Absolute byte offset; takes precedence over since_last."},
			"max_bytes":{"type":"integer","minimum":1,"maximum":1048576,"default":65536},
			"since_last":{"type":"boolean","default":false,"description":"Continue from the session's shared cursor instead of byte 0."},
			"timeout_ms":{"type":"integer","minimum":0,"maximum":60000,"default":0,"description":"Set to 0 to read immediately."},
			"settle_ms":{"type":"integer","minimum":0,"maximum":5000,"default":0,"description":"When waiting, collect output until this much silence within timeout_ms."}
		},
		"required":["session_id"],
		"additionalProperties":false
	}`},
	{"list_sessions", "List running and recently exited PTY sessions to find sessions to reuse or close.", `{"type":"object","properties":{},"additionalProperties":false}`},
	{"close_session", "Terminate and remove a PTY session. Close sessions promptly when you no longer need them.", `{"type":"object","properties":{"session_id":{"type":"string","minLength":1}},"required":["session_id"],"additionalProperties":false}`},
}

// NewMCPServer registers the REPL session tools.
func NewMCPServer(sessions *SessionManager) *mcpserver.MCPServer {
	server := mcpserver.NewMCPServer("repl-mcp", version,
		mcpserver.WithRecovery(), mcpserver.WithInputSchemaValidation(), mcpserver.WithInstructions(serverInstructions))
	for _, definition := range toolDefinitions {
		tool := mcp.NewToolWithRawSchema(definition.name, definition.description, json.RawMessage(definition.schema))
		name := definition.name
		server.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			result, err := runTool(ctx, sessions, name, request.GetArguments())
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			encoded, err := json.MarshalIndent(result, "", "  ")
			if err != nil {
				return mcp.NewToolResultError(fmt.Sprintf("failed to encode tool result: %v", err)), nil
			}
			return mcp.NewToolResultText(string(encoded)), nil
		})
	}
	return server
}

func runTool(ctx context.Context, sessions *SessionManager, name string, input map[string]any) (any, error) {
	args := toolArguments{}
	encoded, err := json.Marshal(input)
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(encoded, &args); err != nil {
		return nil, fmt.Errorf("invalid arguments: %w", err)
	}
	switch name {
	case "create_session":
		config := sessions.defaultConfig()
		config.Env = args.Env
		if args.Cols != nil {
			config.Cols = *args.Cols
		}
		if args.Rows != nil {
			config.Rows = *args.Rows
		}
		if args.IdleTimeoutSeconds != nil {
			config.IdleTimeout = time.Duration(*args.IdleTimeoutSeconds) * time.Second
		}
		if args.RetentionSeconds != nil {
			config.Retention = time.Duration(*args.RetentionSeconds) * time.Second
		}
		if args.OutputLimitBytes != nil {
			config.OutputLimit = *args.OutputLimitBytes
		}
		session, err := sessions.Create(args.Command, args.Args, args.Cwd, config)
		if err != nil {
			return nil, err
		}
		return map[string]any{
			"session_id":           session.id,
			"command":              session.command,
			"cols":                 session.cols,
			"rows":                 session.rows,
			"idle_timeout_seconds": int(session.idleTimeout / time.Second),
			"retention_seconds":    int(session.retention / time.Second),
			"output_limit_bytes":   session.outputLimit,
		}, nil
	case "write":
		n, err := sessions.Write(args.SessionID, args.Input)
		return map[string]any{"session_id": args.SessionID, "bytes_written": n}, err
	case "read":
		opts := ReadOptions{Offset: args.Offset, SinceLast: args.SinceLast}
		if args.MaxBytes != nil {
			opts.Limit = *args.MaxBytes
		}
		if args.TimeoutMS != nil {
			opts.Timeout = time.Duration(*args.TimeoutMS) * time.Millisecond
		}
		if args.SettleMS != nil {
			opts.Settle = time.Duration(*args.SettleMS) * time.Millisecond
		}
		return sessions.Read(ctx, args.SessionID, opts)
	case "list_sessions":
		listed := sessions.List()
		return map[string]any{"sessions": listed, "count": len(listed)}, nil
	case "close_session":
		if err := sessions.Close(args.SessionID); err != nil {
			return nil, err
		}
		return map[string]any{"session_id": args.SessionID, "closed": true}, nil
	default:
		return nil, fmt.Errorf("unknown tool: %s", name)
	}
}
