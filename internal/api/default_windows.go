//go:build windows

package api

func defaultHost() string {
	// Named-pipe listener/client support is completed in the Windows platform milestone.
	return "tcp://127.0.0.1:4765"
}
