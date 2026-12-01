# repl-mcp

![Go 1.25.5](https://img.shields.io/badge/Go-1.25.5-00ADD8?logo=go&logoColor=white)
![MIT License](https://img.shields.io/badge/License-MIT-yellow.svg)

English | [&#20013;&#25991;](README.zh-CN.md)

repl-mcp is a Go service that provides interactive pseudo-terminal sessions over MCP. An AI can start a shell, Python, Frida, SSH, or any other command-line program, keep sending input, and read the output.

## Tools

### `create_session`

Starts the specified executable with its arguments in a PTY session.

| Parameter | Default | Description |
| --- | --- | --- |
| `command` | required | Executable to start. |
| `args` | `[]` | Arguments passed directly, without shell parsing. |
| `cwd` | inherited | Working directory for the command. |
| `cols` / `rows` | `120` / `40` | Terminal size, 1–65535. |
| `env` | `{}` | Environment variables merged into the inherited environment. If `TERM` is absent it defaults to `xterm-256color`. When `PATH` is overridden, it is also used to resolve the executable. |
| `idle_timeout_seconds` | `1800` | Idle reaping timeout; `0` disables idle reaping. |
| `retention_seconds` | `600` | How long output and the session are kept after exit; `0` removes the session as soon as its final output has been drained. |
| `output_limit_bytes` | `1048576` | Retained output buffer, 4096–16777216. |

The response reports the effective settings.

### `write`

Writes text input to a session as-is; to add a newline, the caller appends `\n` to the end of `input`.

### `read`

Reads buffered output and returns the offset for the next read.

| Parameter | Default | Description |
| --- | --- | --- |
| `session_id` | required | Session to read. |
| `offset` | `0` | Absolute byte offset. Takes precedence over `since_last` and does not move the cursor. |
| `since_last` | `false` | Continue from the session's shared cursor. Only one cursor read runs per session at a time. |
| `max_bytes` | `65536` | Maximum bytes returned, 1–1048576. |
| `timeout_ms` | `0` | `0` returns immediately; otherwise waits up to this budget for output, process exit, or the deadline (max 60000). |
| `settle_ms` | `0` | When waiting, return after the output has been quiet for this long; counted inside `timeout_ms` (max 5000). |

The result contains `output`, `next_offset`, `base_offset`, `truncated`, `running`, `exit_code`, and `pending_bytes`. `truncated` means the requested offset had already been discarded; `pending_bytes` is the unread output still buffered after `next_offset`.

Reads never split a UTF-8 character at a chunk boundary. Empty reads and waits do not refresh the idle timer; reads that return data do.

### `list_sessions`

Lists running and recently exited sessions with their command, arguments, working directory, terminal size, state, exit code, timestamps, and buffered byte count. Exited sessions stay listed until their retention period ends.

### `close_session`

Terminates the session and its process tree, then removes it immediately.

## Session lifecycle

- Idle sessions are reaped after their idle timeout (default 30 minutes; `0` disables).
- Exited sessions remain readable for their retention period (default 10 minutes; `0` removes them right after the final output is drained).
- Output is kept in memory, bounded by `output_limit_bytes` (default 1 MiB, maximum 16 MiB).
- There is no hard cap on the number of sessions. The server instructions and tool descriptions tell clients to keep the count small, reuse running sessions, and close unused ones.

Each session runs independently inside the repl-mcp process. Commands and arguments are passed directly to the operating system for execution, without shell string parsing. The service provides no command allowlist or permission isolation, so use it only in trusted environments.

## Installation

### Prebuilt binaries

Prebuilt binaries are published on [GitHub Releases](https://github.com/yynag/repl-mcp/releases) for Linux and macOS. Windows is not supported yet. Release archives follow the naming convention `repl-mcp_{version}_{os}_{arch}.tar.gz`, for example `repl-mcp_1.1.0_darwin_arm64.tar.gz`.

### Build from source

Go 1.25.5 or newer is required. Install the module dependencies before the first build:

```bash
go mod download
go build -trimpath -ldflags '-s -w' -o build/repl-mcp .
```

## Running

Start it from an MCP host over stdio:

```json
{
  "mcpServers": {
    "repl-mcp": {
      "command": "/absolute/path/build/repl-mcp"
    }
  }
}
```

## Testing

Tests and static checks:

```bash
go test -race ./...
go vet ./...
```
