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
paddock ask "summarise this repository"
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

`ask` is the one-shot form, what `codex exec` is to an interactive codex: it
starts an instance, asks one question, prints the answer, and is done. See
[Asking one question](#asking-one-question).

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

## Asking one question

```console
paddock ask "what does this function do?"
paddock ask --image codex -m gpt-5.5 "question"
git diff | paddock ask "review this change"
paddock ask - < prompt.txt
```

The answer goes to stdout and nothing else does, so it can be piped on; what
the agent is doing (tool calls, which image answered, the session to continue)
goes to stderr when that is a terminal. Piped stdin is appended to a prompt
given as an argument in a `<stdin>` block, or is the prompt itself with `-`.
Flags may come before or after the prompt.

**Which agent.** `--image` names one, and a named image is never swapped for
another. Without it, `PADDOCK_IMAGE` (one image, or a comma-separated order),
then `claude`, `codex`, `opencode` in that order. An image that cannot start, or
whose turn fails before it has written anything or called a tool — not
installed, logged out, out of quota — hands the question to the next one. Once
an agent has started answering it is never retried elsewhere: a second agent
would answer on top of half an answer, or repeat what the first one did. The
order is fixed rather than chosen by what the question is about, so the same
command reaches the same agent from one day to the next.

**Model, mode, effort.** `-m/--model`, `--mode`, and `--effort` are applied
through the session configuration the agent advertises, matched by value or by
display name. An image that does not offer the value says so on stderr and
answers with its default: with automatic choice, a model name only one of the
images knows is not an error.

**Permissions.** Nobody may be there to answer a permission request, so
`--approve` decides: `deny` (the default without a terminal) declines every
request, `ask` (the default on a terminal) asks on `/dev/tty`, and `auto` lets
the daemon approve what it can identify and declines the rest. A declined
request is reported on stderr and in the exit status.

**Cleanup.** The instance is created with `autoRemove`, so the daemon stops it
when the turn ends even if `ask` was killed, lost its terminal, or dropped its
SSH session. `--keep` leaves it running instead. The conversation stays in the
agent's own history: `paddock load --name NAME --session ID IMAGE` continues it.

Other flags: `--json` prints journal events as NDJSON instead of the answer,
`-o FILE` also writes the final answer to a file, `--timeout 5m` cancels the
turn, `--cwd` and `--mcp` are as for `run`.

| Exit | Meaning |
| --- | --- |
| 0 | answered |
| 1 | no image could answer, or the daemon failed |
| 3 | the agent refused |
| 4 | the agent stopped at a limit (`max_tokens`, `max_turn_requests`) |
| 5 | answered, but a permission request was declined, so the answer may be incomplete |
| 124 | `--timeout` passed; the turn was cancelled |
| 130 | interrupted; the turn was cancelled |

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
