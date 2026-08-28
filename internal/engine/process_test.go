package engine

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestResolveCommandUsesInstancePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable fixture permissions are Unix-specific")
	}
	directory := t.TempDir()
	executable := filepath.Join(directory, "user-agent")
	if err := os.WriteFile(executable, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := resolveCommand("user-agent", map[string]string{"PATH": directory})
	if err != nil {
		t.Fatal(err)
	}
	if got != executable {
		t.Fatalf("resolveCommand() = %q, want %q", got, executable)
	}
}

func TestResolveCommandDoesNotFallBackWhenInstancePathIsSet(t *testing.T) {
	if _, err := resolveCommand("go", map[string]string{"PATH": t.TempDir()}); err == nil {
		t.Fatal("resolveCommand() unexpectedly used the daemon PATH")
	}
}

func TestMergeEnvironmentReplacesValues(t *testing.T) {
	got := mergeEnvironment([]string{"PATH=/daemon/bin", "HOME=/daemon"}, map[string]string{
		"PATH": "/user/bin",
		"HOME": "/home/user",
	})

	counts := map[string]int{}
	values := map[string]string{}
	for _, entry := range got {
		for _, key := range []string{"PATH", "HOME"} {
			prefix := key + "="
			if len(entry) >= len(prefix) && entry[:len(prefix)] == prefix {
				counts[key]++
				values[key] = entry[len(prefix):]
			}
		}
	}
	if counts["PATH"] != 1 || values["PATH"] != "/user/bin" {
		t.Fatalf("PATH entries = %d, value = %q", counts["PATH"], values["PATH"])
	}
	if counts["HOME"] != 1 || values["HOME"] != "/home/user" {
		t.Fatalf("HOME entries = %d, value = %q", counts["HOME"], values["HOME"])
	}
}
