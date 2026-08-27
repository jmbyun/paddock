# Installation and daemon endpoints

icoop currently builds from source. Release packaging will publish standalone
binaries for Linux, macOS, and Windows.

```console
go build -o bin/icoop ./cmd/icoop
```

## Linux

The default endpoint is `$XDG_RUNTIME_DIR/icoop.sock`, falling back to
`/tmp/icoop-<uid>/icoop.sock`. Run `icoop daemon` as a user service so it shares
the user's credentials and agent session stores.

## macOS

The default endpoint is `/tmp/icoop-<uid>/icoop.sock`. Run `icoop daemon` from
a LaunchAgent under the logged-in user.

## Windows

The default endpoint is the user-accessible named pipe
`npipe:////./pipe/icoop_engine`. Child adapters are assigned to a Windows Job
Object configured with kill-on-close, so daemon termination reclaims the full
process tree. A per-user startup task is preferred over a system account service.

## Explicit TCP

All platforms support an explicitly selected TCP endpoint:

```console
icoop daemon --host tcp://127.0.0.1:4765
icoop ps --host tcp://127.0.0.1:4765
```

TCP has no authentication in the pre-release engine; bind it only to loopback
or another trusted local transport.

