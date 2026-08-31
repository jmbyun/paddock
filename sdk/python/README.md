# paddock-py

Python client for the paddock Engine HTTP API. It will provide synchronous and
asynchronous clients, typed request/response models, and iterators over NDJSON
event streams.

```python
from paddock import Client

client = Client()
instance = client.run(
    "claude",
    name="my-agent",
    cwd="/workspace",
    environment={"MY_TOKEN": "…"},
    mcp_servers=[{"name": "quest", "command": "/usr/bin/python3", "args": ["/app/mcp.py"]}],
)
```

