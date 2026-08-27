#!/bin/sh
set -eu

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
cd "$ROOT"

VERSION=${ICOOP_VERSION:-$(git describe --tags --always --dirty 2>/dev/null || printf 'dev')}
DOWNLOADS="$ROOT/site/downloads"
GO_CACHE=${GOCACHE:-/tmp/icoop-go-build}
GO_MOD_CACHE=${GOMODCACHE:-/tmp/icoop-go-mod}

mkdir -p "$DOWNLOADS"

env GOCACHE="$GO_CACHE" GOMODCACHE="$GO_MOD_CACHE" go test ./...

for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64; do
  target_os=${target%/*}
  target_arch=${target#*/}
  suffix=""
  if [ "$target_os" = windows ]; then suffix=".exe"; fi
  name="icoop-$target_os-$target_arch$suffix"
  printf 'building %s\n' "$name"
  env GOCACHE="$GO_CACHE" GOMODCACHE="$GO_MOD_CACHE" GOOS="$target_os" GOARCH="$target_arch" \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "$DOWNLOADS/$name" ./cmd/icoop
  (cd "$DOWNLOADS" && sha256sum "$name" >"$name.sha256")
done

docker compose up -d --build --remove-orphans
docker compose ps
