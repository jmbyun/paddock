# Paddock

Paddock is a local daemon and CLI for running coding agents through the Agent Client Protocol (ACP).

Ask a single question from a shell, or keep an agent running while an application queues prompts, handles permission requests, and follows the conversation. [libredive](https://github.com/IMSVAI/libredive) uses Paddock to manage its agents on Windows.

## Quick start

Build the CLI and daemon from the repository root with **Go 1.26 or later**. Both live in the same executable.

```sh
go build -o bin/paddock ./cmd/paddock
./bin/paddock daemon
```

On Windows, use PowerShell.

```powershell
go build -o bin/paddock.exe ./cmd/paddock
.\bin\paddock.exe daemon
```

Leave the daemon running. In a second terminal, add the build directory to your PATH or use the executable's full path. Install and sign in to the [agent](#supported-agents) you want to use under the same account as the daemon.

```sh
paddock version
paddock ps
paddock ask --image codex "What does this project do?"
```

### Linux and macOS installer

The [installer](site/public/install.sh) downloads the binary for amd64 or arm64, verifies its SHA-256 checksum, and starts a per-user service using systemd on Linux or launchd on macOS. If you use the service, skip the manual daemon step above.

```sh
curl -fsSL https://paddock.byun.me/install.sh -o install.sh
sh install.sh
```

The default destination is `~/.local/bin`. Set `PADDOCK_BIN_DIR` to change it or `PADDOCK_INSTALL_BASE_URL` to use a different download host. Run `sh install.sh --uninstall` to remove the service and executable. See [installation notes](docs/install.md).

## Supported agents

An **image** is Paddock's name for an agent launch configuration. The daemon starts the corresponding program directly. Make sure its PATH includes the required executable.

| Image | Harness | Default launch behavior |
| --- | --- | --- |
| `claude` | Claude Code | Prefer `claude-agent-acp`, then use npx with `@agentclientprotocol/claude-agent-acp`. |
| `codex` | OpenAI Codex | Try `codex-agent-acp`, then `codex-acp` from `@agentclientprotocol/codex-acp`, then npx with that package. |
| `opencode` | OpenCode | `opencode acp` |
| `antigravity` | Google Antigravity | `agy_acp_server` with `--uid=` on Linux only |
| `copilot` | GitHub Copilot | `copilot --acp --stdio` |
| `kilo` | Kilo | `kilo acp` |
| `grok` | Grok Build | `grok agent stdio` |

The npx fallback needs Node.js and npm and can download packages on first use. Antigravity requires Google's separate ACP server and its companion harness. Keep them together and authenticate the server before opening a session. See [image definitions](internal/engine/images.go) and [executable resolution](internal/engine/process.go).

## How it works

```text
CLI or application
        │ HTTP over a Windows named pipe or Unix socket
        ▼
Paddock daemon ── instance lifecycle, turn queues, event journal
        │ ACP over stdin/stdout
        ▼
Agent adapter ── provider session and tools
```

An **instance** is a named, running agent with a working directory, environment, and provider session ID. A **session** is the conversation stored by the provider. Stopping an instance leaves that history with the provider. A **turn** is one queued prompt and the agent's response.

The daemon keeps a bounded event journal in memory. Its state file stores information needed to reconnect, including queued prompts, environment overrides, and MCP server definitions. Keep that file private.

## CLI

Use `paddock COMMAND --help` for command flags. Put options before positional arguments. The `ask` command also accepts flags after the prompt. Use `--host ENDPOINT` on the daemon and client commands to override the [default endpoint](#configuration).

### Ask one question

```sh
paddock ask --image claude --timeout 5m "Summarize the test suite."
git diff | paddock ask --approve deny "Review this change for bugs."
paddock ask - < prompt.txt
```

The answer goes to stdout. A piped input stream becomes the prompt when the argument is missing or `-`. With a prompt argument, Paddock appends the input in a `<stdin>` block.

| Flag | Purpose |
| --- | --- |
| `--image IMAGE` | Use only this agent. |
| `--cwd DIR`, `--mcp JSON` | Set the working directory and MCP servers as for `run`. |
| `-m` / `--model`, `--mode`, `--effort` | Select advertised session options. An unsupported value produces a warning and leaves the default in place. |
| `--approve deny`, `ask`, or `auto` | Decline requests, prompt interactively, or approve recognized requests and decline the rest. The default is `ask` when stderr is a terminal and a controlling terminal is available, otherwise `deny`. |
| `--json` | Stream journal events as newline-delimited JSON (NDJSON). |
| `-o FILE` | Also save the final answer to a file. |
| `--timeout DURATION` | Cancel after a duration such as `90s` or `5m`. |
| `--keep` | Leave the instance running after the question. |

Without `--image`, Paddock uses the comma-separated order in `PADDOCK_IMAGE`. If unset, it tries `claude`, `codex`, `opencode`, then `antigravity`. A retryable failure can advance to the next image only before the agent produces output or calls a tool. Pin an image when the prompt should go to a single provider.

**Exit codes** for `ask` are `0` for success, `1` for an error, `3` for refusal, `4` for an agent limit, `5` for a declined permission with a potentially incomplete answer, `124` for timeout, and `130` for interruption or cancellation.

### Keep an instance running

```sh
paddock run --name review --cwd . claude
paddock ps --json
paddock exec review '{"method":"session/prompt","params":{"prompt":[{"type":"text","text":"Summarize README.md."}]}}'
paddock logs --tail 20 review
paddock stop review
```

- `run --name NAME [--cwd DIR] IMAGE` starts a detached instance. The name must be unique. The working directory defaults to the current directory.
- `ps [--json]` lists running instances. `exec NAME JSON` sends an ACP frame and streams the result. Paddock supplies the session ID for `session/` methods.
- `logs [--tail N] [--follow | -f] NAME` replays history and optionally follows new events. `stop NAME` stops the instance.
- `--mcp` accepts an array of ACP MCP server definitions inline or from a file, for example `paddock run --name tools --mcp @mcp.json codex`. The daemon reuses the definitions on reconnect.

### Reopen a conversation

```sh
paddock sessions --image codex --cwd . --limit 10 --json
paddock load --name review-again --session SESSION_ID --cwd . codex
```

Replace `SESSION_ID` with a returned ID and use the original image and working directory. Both `load` and `resume` require `--name` and `--session`, accept `--cwd` and `--mcp`, and require the adapter to advertise `loadSession`. Use `load` to stream history or `resume` to reconnect without replay.

`sessions` lists the most recently updated conversations first, with a default limit of 50 and a maximum of 500. Claude and Codex support `--all` across directories through local transcript scans. OpenCode and Antigravity require a directory for ACP `session/list`. The CLI defaults to the current directory. The other three images have no session listing implementation.

## HTTP API

All paths below include the version prefix. Send JSON request bodies. Stream responses use one JSON object per line. See the [server routes](internal/api/server.go) for the full implementation and [OpenAPI](api/openapi.yaml) for the core schemas.

| Method | Path | Action |
| --- | --- | --- |
| GET | `/v1/_ping` | Check readiness. Returns plain text `OK`. |
| GET | `/v1/instances` | List instances. |
| GET | `/v1/sessions` | List provider sessions with optional `cwd`, repeated `image`, and `limit`. |
| POST | `/v1/instances` | Start a new session with `name`, `image`, and an existing absolute `cwd`. |
| POST | `/v1/instances/load` | Supply `sessionId` and stream history followed by `paddock/instance`. |
| POST | `/v1/instances/resume` | Supply `sessionId` and return the reconnected instance. |
| POST | `/v1/managed-instances` | Start with a validated `managedCommand` array. |
| POST | `/v1/managed-instances/load` | Load a session with a validated managed adapter. |
| POST | `/v1/instances/{name}/exec` | Forward an ACP method or answer a pending request by ID. |
| GET | `/v1/instances/{name}/logs` | Replay agent output with optional `tail` and `follow=true`. |
| POST | `/v1/instances/{name}/turns` | Queue `params`, optionally with `interrupt: true`. Returns HTTP 202 and a snapshot. |
| POST | `/v1/instances/{name}/turns/cancel` | Cancel the current turn. Include `{"clearQueue":true}` to discard queued turns. |
| GET | `/v1/instances/{name}/state` | Inspect the current turn, queue, pending requests, config options, and last sequence. |
| GET | `/v1/instances/{name}/events` | Replay the journal and optionally follow live events. |
| POST | `/v1/instances/{name}/config` | Set an advertised option with `configId` and `value`. |
| POST | `/v1/instances/{name}/auto-approve` | Set `enabled` for automatic permission handling. Resets on daemon restart. |
| POST | `/v1/instances/{name}/stop` | Stop the instance. Returns HTTP 204. |

For example, with a running instance named `review`, send this body to `POST /v1/instances/review/turns`.

```json
{
  "params": {
    "prompt": [{"type": "text", "text": "Which tests cover session replay?"}]
  }
}
```

Follow `GET /v1/instances/review/events?follow=true` for progress. Ignore blank keepalive lines. On reconnect, use `since=N` to receive events with a sequence greater than N. For older pages, `before=N&limit=50` returns the latest 50 retained events with a sequence less than N.

Creation requests may also include `environment`, `mcpServers`, and `autoRemove`. Only managed routes accept `managedCommand`. They validate paths and arguments against the [installed layout](internal/engine/managed.go).

## Configuration

Endpoint precedence is `--host`, then `PADDOCK_HOST`, then the platform default. Use `paddock daemon --state FILE` to override the state file.

| Platform | Default endpoint | Default state file |
| --- | --- | --- |
| Windows | `npipe:////./pipe/paddock_engine` | `%LOCALAPPDATA%\paddock\state.json` |
| Linux and macOS | `unix://$XDG_RUNTIME_DIR/paddock.sock` | `$XDG_STATE_HOME/paddock/state.json` |

Without `XDG_RUNTIME_DIR`, Paddock creates `paddock-<uid>/paddock.sock` under the OS temporary directory. Without `XDG_STATE_HOME`, it uses `~/.local/state` as the state root.

**Keep the daemon private.** A client can launch processes and send prompts. The optional TCP transport has no built-in authentication or TLS. Use a local socket or named pipe whenever possible. For a loopback TCP endpoint, pass `--host tcp://127.0.0.1:4765` to both daemon and client.

| Environment variable | Where it applies |
| --- | --- |
| `PADDOCK_IMAGE` | Default image or ordered list for `ask`. |
| `PADDOCK_IMAGE_<IMAGE>_COMMAND` | Override a built-in image command on the daemon. Use uppercase image names and a JSON argument array for paths containing spaces. |
| `CLAUDE_CONFIG_DIR`, `CODEX_HOME` | Override the locations scanned for Claude and Codex history. |
| `PADDOCK_MANAGED_AGENTS_DIR` | Set the absolute root for managed adapter installations. |
| `PADDOCK_SHARE_IMAGES` | Comma-separated images eligible to share an adapter process, for example `codex`. Sharing is off by default. |
| `PADDOCK_SHARE_TMPDIR` | Temporary directory for shared processes. |

With sharing enabled, compatible instances use separate sessions in one process. Only `session/` methods are allowed through `exec` on a shared instance. Shared instances use the journal for logs and lose their adapter together if the process exits.

## Development

Run `go test ./...` and `go vet ./...` for the engine and CLI. The repository also includes [Python](sdk/python/) and [JavaScript](sdk/js/) clients. With Python 3.11+, Node.js 22+, npm, and Make installed, run `npm ci` followed by `make check` to include both SDK checks.

## License

Paddock is distributed under the [MIT License](LICENSE).
