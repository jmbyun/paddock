# paddock

paddock is a local daemon and command-line interface for running and managing
ACP agents with a Docker-like workflow.

```text
paddock CLI ─────┐
               ├── HTTP API ── paddock daemon ── ACP agent processes
applications ──┘
```

The initial built-in ACP images are `claude`, `codex`, and `opencode`. An ACP
instance consists of an adapter process tree, working directory, environment,
and provider-owned session. Conversation history remains in the underlying
agent's session store; paddock persists only the metadata needed to manage
instances safely.

## CLI

```console
paddock run --name my-agent --cwd /workspace claude
paddock run --name with-tools --cwd /workspace --mcp @mcp.json claude
paddock ps
paddock sessions --cwd /workspace
paddock exec my-agent '{"method":"session/prompt","params":{"prompt":[]}}'
paddock logs --tail 100 --follow my-agent
paddock stop my-agent
paddock resume --name resumed --cwd /workspace --session SESSION_ID claude
paddock load --name loaded --cwd /workspace --session SESSION_ID claude
```

`run`, `resume`, and `load` always create detached daemon-owned instances.
`resume` reconnects without replaying history; `load` reconnects and streams
the provider's complete ACP history replay. An image that does not offer
`loadSession` is refused both, and says so instead of failing partway through a
reconnect.

`sessions` lists the conversations already in the agents' own history —
including the ones behind instances that have since been stopped — so a client
can offer one to reopen. It comes back newest activity first with a title, which
is all `load` needs besides a new instance name.

A listing is scoped to a working directory, and defaults to the current one.
That is not a convenience: ACP scopes `session/list` to a directory, every agent
organises its history the same way, and it is the question worth asking. Pass
`--all` for every directory, which the file-backed images can answer and
`opencode` cannot.

`claude` and `codex` write transcripts paddock reads directly, which costs
nothing and works with no agent running. `opencode` keeps its history in a
database that is none of paddock's business, so it is asked over ACP
`session/list` instead — correct for the same reason it is slower, since it
starts an adapter to ask. Nothing is ever written back to any of them.

MCP servers passed with `--mcp` (`mcpServers` in the API) belong to the
instance, not to one session opening: the daemon declares them again on every
session it opens for that instance, including history replays and the
reconnects it performs after its own restart.

## Monorepo

```text
api/             versioned HTTP API contract
cmd/paddock/       Go CLI and daemon entry point
internal/        private Go engine packages
sdk/python/      Python package (`paddock-py`)
sdk/js/          JavaScript/TypeScript package (`paddock`)
docs/            architecture and development documentation
```

The Go engine, Python SDK, and JavaScript SDK are released independently. The
OpenAPI document under `api/` is their shared contract.

## Start the daemon

```console
go build -o bin/paddock ./cmd/paddock
bin/paddock daemon
```

By default, paddock uses a user-owned Unix socket on Linux/macOS and
`npipe:////./pipe/paddock_engine` on Windows. Like Docker, clients select a
different endpoint with `--host` or `PADDOCK_HOST`:

```console
PADDOCK_HOST=tcp://127.0.0.1:4765 paddock ps
```

See [installation and service notes](docs/install.md) for platform details.

## Install

Linux and macOS users can install the latest self-hosted build and register a
per-user daemon service in one command:

```console
curl -fsSL https://paddock.byun.me/install.sh | sh
```

To uninstall:

```console
curl -fsSL https://paddock.byun.me/install.sh | sh -s -- --uninstall
```

The download website is deployed from this repository with `./dock.sh`. It
builds all release binaries and serves the static site on `0.0.0.0:3710` for
the external gatekeeper proxy.

## Development

Requirements:

- Go 1.26 or newer
- Python 3.11 or newer
- Node.js 22 or newer

Run the checks available on the current machine:

```console
make check
```

The project is currently pre-release. The `/v1` HTTP API is usable, but backward
compatibility is not guaranteed until the first stable release.
