# Architecture

## Product model

An **image** is one of the locally installed ACP implementations: `claude`,
`codex`, `opencode`, or `antigravity`. An **instance** is a daemon-owned adapter process tree
with a working directory, environment, and provider session identifier.

The underlying agent remains the source of truth for conversation history.
paddock stores instance metadata only; `load` and `logs` obtain history through
ACP `session/load`. ACP `session/resume` reconnects without replay.

Stopped instances disappear from the active registry and their names may be
reused immediately. Their provider sessions are not deleted, and `sessions`
finds them again.

Session discovery is scoped to a working directory. ACP scopes `session/list`
that way, every agent organises its history that way, and a client asking "what
was I doing in this project" is asking the same question. A listing without a
directory is possible but partial.

Two sources sit behind one call. claude transcripts and codex rollouts are read
directly for the session identifier, working directory, and title: no adapter
process, cheap enough for an interactive client, and available with no agent
running. Reading them is bounded rather than exhaustive — candidates are ordered
by last write and a query stops at a file and byte budget per image, so a
directory with little in it cannot cost an account's entire history, and
truncation only ever drops the oldest sessions. opencode keeps its history in a
database and antigravity in its own trajectory files, which paddock does not
open; each is asked over ACP `session/list`, starting an adapter for the
question and stopping it after. The images are asked concurrently. Nothing is written
back to either kind of store.

An image that cannot answer — not installed, or asked without the directory it
needs — is left out of the listing rather than failing it, so one agent's
absence does not cost the others. Naming exactly one image is the exception: a
client that specific is given the reason.

## Components

```text
                         local transport
┌───────────┐ HTTP/NDJSON  ┌──────────────┐ stdio JSON-RPC ┌─────────────┐
│ paddock CLI ├─────────────►│ paddock daemon ├───────────────►│ ACP adapter │
└───────────┘              └──────────────┘                └─────────────┘
                                  ▲
┌────────────┐                    │
│ application├────────────────────┘
└────────────┘
```

The default endpoint follows Docker's local-first model:

- Linux/macOS: Unix domain socket in the user's runtime directory
- Windows: named pipe
- Optional: explicitly configured HTTP/TCP endpoint

The CLI resolves an endpoint from its flag, then `PADDOCK_HOST`, then the
platform default. Binding TCP beyond loopback requires explicit configuration
and authentication is a later API concern.

## Lifecycle rules

- Instance names are globally unique among active instances.
- `run`, `load`, and `resume` require an absolute, existing working directory.
- The CLI resolves omitted `--cwd` to its current directory before calling the API.
- Only one `exec` turn may be active per instance; conflicts return HTTP 409.
- The daemon injects the instance's provider session ID into `session/*` params.
- `load` and `resume` require an image that advertises `loadSession` on
  initialize. The daemon remembers each image's answer for the rest of its
  generation, so a repeat attempt is refused without starting an adapter, and
  reports it on both instances and listed sessions.
- MCP servers are instance-level. They are declared verbatim on `session/new`,
  `session/load`, and `session/resume`, so every reconnect — including the
  temporary process behind `logs` — offers the agent the same tools.
- An exec stream ends at the JSON-RPC response matching its generated request ID.
- A turn is journaled as ended only after everything the agent wrote before its
  answer: the answer reaches the daemon directly while updates travel through
  the instance's observer, so the turn waits on a fence for the observer to
  catch up.
- An `autoRemove` instance is stopped by the daemon when its last queued turn
  ends, when no turn was ever queued within two minutes, or when an
  outstanding turn has been silent for thirty minutes. Stopping an instance
  ends every events stream following it.
- Client disconnection does not transfer process ownership away from the daemon.
- Daemon startup reaps process trees recorded by a previous daemon generation.
- Stop requests graceful shutdown, then terminates, then force-kills and verifies
  that the entire process tree is gone.

On Unix, instances own a process group. On Windows, they own a Job Object with
kill-on-close semantics. Platform differences remain behind the process and
listener package interfaces.

## Repository boundaries

The OpenAPI contract under `api/` is authoritative for the Engine HTTP API.
Language SDKs do not import Go code and the daemon does not import an SDK.
Contract fixtures and black-box conformance tests will be shared under `test/`.

Versioning is independent:

- Engine and CLI: Git release and native binaries
- Python: `paddock-py` package
- JavaScript: `paddock` package
- HTTP API: `/v1` path plus negotiated engine metadata

SDK releases state the Engine API versions they support.

## Bidirectional ACP requests

ACP agents may issue JSON-RPC requests such as permission prompts while a user
turn is streaming. The original agent request appears in the `exec` NDJSON
stream. A client answers it with another `exec` call containing the JSON-RPC
response object (`id` plus `result` or `error`). Method calls receive daemon-
generated request IDs; response frames retain the agent-generated ID.
