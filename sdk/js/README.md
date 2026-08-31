# paddock JavaScript SDK

TypeScript-first client for the paddock Engine HTTP API. It will expose raw ACP
events and async iterables for `exec`, `load`, and `logs` streams.

```ts
const instance = await new Client().run("claude", {
  name: "my-agent",
  cwd: "/workspace",
  mcpServers: [{ name: "quest", command: "/usr/bin/python3", args: ["/app/mcp.py"] }],
});
```

