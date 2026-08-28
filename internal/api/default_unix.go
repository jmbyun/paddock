//go:build !windows

package api

import (
	"fmt"
	"os"
	"path/filepath"
)

func defaultHost() string {
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" {
		base = filepath.Join(os.TempDir(), "paddock-"+fmtUID())
	}
	return "unix://" + filepath.Join(base, "paddock.sock")
}

func fmtUID() string {
	return fmt.Sprintf("%d", os.Getuid())
}
