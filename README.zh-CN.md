# repl-mcp

[English](README.md) | 中文

repl-mcp 是一个通过 MCP 提供交互式伪终端会话的 Go 服务。AI 可以启动 Shell、Python、Frida、SSH 或其他命令行程序，持续发送输入并读取输出。

## 工具

### `create_session`

在 PTY 会话中启动指定可执行文件及参数。

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `command` | 必填 | 要启动的可执行文件。 |
| `args` | `[]` | 直接传入的参数，不经 shell 解析。 |
| `cwd` | 继承 | 命令的工作目录。 |
| `cols` / `rows` | `120` / `40` | 终端尺寸，范围 1–65535。 |
| `env` | `{}` | 合并进继承环境的环境变量。`TERM` 缺失时默认为 `xterm-256color`；覆盖 `PATH` 时也用它解析可执行文件。 |
| `idle_timeout_seconds` | `1800` | 空闲回收超时；`0` 表示永不回收。 |
| `retention_seconds` | `600` | 退出后输出与会话的保留时长；`0` 表示排空最后一段输出后立即删除。 |
| `output_limit_bytes` | `1048576` | 输出缓冲上限，范围 4096–16777216。 |

返回体包含实际生效的配置。

### `write`

将文本原样写入会话；需要换行时由调用方在 `input` 末尾添加 `\n`。

### `read`

读取缓冲输出，并返回下一次读取使用的偏移。

| 参数 | 默认值 | 说明 |
| --- | --- | --- |
| `session_id` | 必填 | 要读取的会话。 |
| `offset` | `0` | 绝对字节偏移；优先于 `since_last`，且不移动游标。 |
| `since_last` | `false` | 从会话共享游标继续读取；同一会话同时只允许一个游标读。 |
| `max_bytes` | `65536` | 单次最多返回的字节数，范围 1–1048576。 |
| `timeout_ms` | `0` | `0` 立即返回；大于 0 时在该预算内等待新输出、进程退出或超时（上限 60000）。 |
| `settle_ms` | `0` | 等待时，输出静默达到该时长后返回；计入 `timeout_ms` 总预算（上限 5000）。 |

返回字段：`output`、`next_offset`、`base_offset`、`truncated`、`running`、`exit_code`、`pending_bytes`。`truncated` 表示请求的偏移已超出保留范围；`pending_bytes` 表示 `next_offset` 之后仍未读取的缓冲字节数。

读取不会在分块边界切断 UTF-8 字符。空读和等待不刷新空闲计时；返回实际数据的读取会刷新。

### `list_sessions`

列出运行中以及刚退出的会话，包含命令、参数、工作目录、终端尺寸、状态、退出码、时间戳和缓冲字节数。已退出会话在保留期内仍会列出。

### `close_session`

终止会话及其进程树，并立即移除会话。

## 会话生命周期

- 空闲会话达到空闲超时后被回收（默认 30 分钟；`0` 表示关闭该行为）。
- 已退出会话在保留期内仍可读取（默认 10 分钟；`0` 表示输出排空后立即删除）。
- 输出保存在内存中，受 `output_limit_bytes` 限制（默认 1 MiB，最大 16 MiB）。
- 会话数量没有硬上限；服务级提示词与工具描述会引导客户端控制数量、复用运行中的会话，并及时关闭不用的会话。

每个会话独立运行于 repl-mcp 进程，命令和参数直接传给操作系统执行，不经 shell 字符串解析。服务不提供命令白名单或权限隔离，请仅在可信环境中使用。

## 安装

### 预编译二进制

可从 [GitHub Releases](https://github.com/yynag/repl-mcp/releases) 下载 Linux 和 macOS 的预编译二进制；暂不支持 Windows。发布包遵循 `repl-mcp_{version}_{os}_{arch}.tar.gz` 命名规则，例如 `repl-mcp_1.1.0_darwin_arm64.tar.gz`。

### 源码构建

需要 Go 1.25.5 或更新版本。首次构建前安装模块依赖：

```bash
go mod download
go build -trimpath -ldflags '-s -w' -o build/repl-mcp .
```

## 运行

MCP Host 使用 stdio 启动：

```json
{
  "mcpServers": {
    "repl-mcp": {
      "command": "/绝对路径/build/repl-mcp"
    }
  }
}
```

## 测试

测试与静态检查：

```bash
go test -race ./...
go vet ./...
```
