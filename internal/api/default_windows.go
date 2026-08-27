//go:build windows

package api

func defaultHost() string {
	return "npipe:////./pipe/icoop_engine"
}
