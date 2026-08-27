//go:build !windows

package api

import (
	"context"
	"fmt"
	"net"
)

func listenNamedPipe(endpoint string) (net.Listener, error) {
	return nil, fmt.Errorf("named pipes are unavailable on this platform: %s", endpoint)
}

func namedPipeDialer(endpoint string) func(context.Context, string, string) (net.Conn, error) {
	return func(context.Context, string, string) (net.Conn, error) {
		return nil, fmt.Errorf("named pipes are unavailable on this platform: %s", endpoint)
	}
}
