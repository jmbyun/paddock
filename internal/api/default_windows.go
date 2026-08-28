//go:build windows

package api

func defaultHost() string {
	return "npipe:////./pipe/paddock_engine"
}
