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

## Planned CLI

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

## Development

Requirements:

- Go 1.26 or newer
- Python 3.11 or newer
- Node.js 22 or newer

Run the checks available on the current machine:

```console
make check
```

