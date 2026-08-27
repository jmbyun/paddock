# icoop

icoop is a local daemon and command-line interface for running and managing
ACP agents with a Docker-like workflow.

```text
icoop CLI ─────┐
               ├── HTTP API ── icoop daemon ── ACP agent processes
applications ──┘
```

The initial built-in ACP images are `claude`, `codex`, and `opencode`. An ACP
instance consists of an adapter process tree, working directory, environment,
and provider-owned session. Conversation history remains in the underlying
agent's session store; icoop persists only the metadata needed to manage
instances safely.

## CLI

```console
icoop run --name my-agent --cwd /workspace claude
icoop ps
icoop exec my-agent '{"method":"session/prompt","params":{"prompt":[]}}'
icoop logs --tail 100 --follow my-agent
icoop stop my-agent
icoop resume --name resumed --cwd /workspace --session SESSION_ID claude
icoop load --name loaded --cwd /workspace --session SESSION_ID claude
```

`run`, `resume`, and `load` always create detached daemon-owned instances.
`resume` reconnects without replaying history; `load` reconnects and streams
the provider's complete ACP history replay.

## Monorepo

```text
api/             versioned HTTP API contract
cmd/icoop/       Go CLI and daemon entry point
internal/        private Go engine packages
sdk/python/      Python package (`icoop-py`)
sdk/js/          JavaScript/TypeScript package (`icoop`)
docs/            architecture and development documentation
```

The Go engine, Python SDK, and JavaScript SDK are released independently. The
OpenAPI document under `api/` is their shared contract.

## Start the daemon

```console
go build -o bin/icoop ./cmd/icoop
bin/icoop daemon
```

By default, icoop uses a user-owned Unix socket on Linux/macOS and
`npipe:////./pipe/icoop_engine` on Windows. Like Docker, clients select a
different endpoint with `--host` or `ICOOP_HOST`:

```console
ICOOP_HOST=tcp://127.0.0.1:4765 icoop ps
```

See [installation and service notes](docs/install.md) for platform details.

## Install

Linux and macOS users can install the latest self-hosted build and register a
per-user daemon service in one command:

```console
curl -fsSL https://icoop.byun.me/install.sh | sh
```

To uninstall:

```console
curl -fsSL https://icoop.byun.me/install.sh | sh -s -- --uninstall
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
