# Internal engine packages

Packages below this directory are private implementation details of the Go
daemon and CLI. Planned boundaries:

- `api`: HTTP server, streaming responses, and Go API client
- `acp`: stdio JSON-RPC transport and the small subset of typed ACP messages
- `daemon`: instance registry and lifecycle state machine
- `image`: built-in claude, codex, opencode, and antigravity image definitions
- `process`: cross-platform process-tree ownership and cleanup
- `state`: atomic persistence of instance metadata
- `transport`: Unix socket, Windows named-pipe, and optional TCP listeners

ACP payloads should remain `json.RawMessage` unless the engine must interpret
them. paddock is a supervisor and transport, not another complete ACP SDK.

