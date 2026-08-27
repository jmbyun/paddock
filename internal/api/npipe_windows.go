//go:build windows

package api

import (
	"context"
	"net"
	"strings"

	"github.com/Microsoft/go-winio"
)

func namedPipePath(endpoint string) string {
	path := strings.TrimPrefix(endpoint, "npipe://")
	path = strings.TrimPrefix(path, "//./pipe/")
	path = strings.TrimPrefix(path, "./pipe/")
	return `\\.\pipe\` + strings.TrimLeft(path, "/\\")
}

func listenNamedPipe(endpoint string) (net.Listener, error) {
	return winio.ListenPipe(namedPipePath(endpoint), &winio.PipeConfig{
		SecurityDescriptor: "D:P(A;;GA;;;OW)",
		InputBufferSize:    64 * 1024,
		OutputBufferSize:   64 * 1024,
	})
}

func namedPipeDialer(endpoint string) func(context.Context, string, string) (net.Conn, error) {
	path := namedPipePath(endpoint)
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		return winio.DialPipeContext(ctx, path)
	}
}
