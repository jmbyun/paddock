package api

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func ResolveHost(flagValue string) string {
	if flagValue != "" {
		return flagValue
	}
	if value := os.Getenv("PADDOCK_HOST"); value != "" {
		return value
	}
	return defaultHost()
}

func DefaultStatePath() string {
	if runtime.GOOS == "windows" {
		return filepath.Join(os.Getenv("LOCALAPPDATA"), "paddock", "state.json")
	}
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, _ := os.UserHomeDir()
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "paddock", "state.json")
}

func Listen(endpoint string) (net.Listener, error) {
	switch {
	case strings.HasPrefix(endpoint, "unix://"):
		path := strings.TrimPrefix(endpoint, "unix://")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return nil, err
		}
		if connection, err := net.DialTimeout("unix", path, 250*time.Millisecond); err == nil {
			_ = connection.Close()
			return nil, fmt.Errorf("paddock daemon is already listening on %s", endpoint)
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		listener, err := net.Listen("unix", path)
		if err == nil {
			_ = os.Chmod(path, 0o600)
		}
		return listener, err
	case strings.HasPrefix(endpoint, "tcp://"):
		return net.Listen("tcp", strings.TrimPrefix(endpoint, "tcp://"))
	case strings.HasPrefix(endpoint, "npipe://"):
		return listenNamedPipe(endpoint)
	default:
		return nil, fmt.Errorf("unsupported endpoint %q", endpoint)
	}
}
