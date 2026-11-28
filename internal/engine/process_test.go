package engine

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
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

func TestResolveImageCommandPrefersInstalledAdapter(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable fixture permissions are Unix-specific")
	}
	directory := t.TempDir()
	adapter := filepath.Join(directory, "claude-agent-acp")
	if err := os.WriteFile(adapter, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	command, args, err := resolveImageCommand(Image{
		Name:                "claude",
		Command:             []string{"npx", "-y", "claude-agent-acp"},
		PreferredExecutable: "claude-agent-acp",
	}, map[string]string{"PATH": directory})
	if err != nil {
		t.Fatal(err)
	}
	if command != adapter || len(args) != 0 {
		t.Fatalf("resolveImageCommand() = %q %#v, want %q with no arguments", command, args, adapter)
	}
}

func TestResolveImageCommandFallsBackToImageCommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable fixture permissions are Unix-specific")
	}
	directory := t.TempDir()
	npx := filepath.Join(directory, "npx")
	if err := os.WriteFile(npx, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	command, args, err := resolveImageCommand(Image{
		Name:                "claude",
		Command:             []string{"npx", "-y", "claude-agent-acp"},
		PreferredExecutable: "claude-agent-acp",
	}, map[string]string{"PATH": directory})
	if err != nil {
		t.Fatal(err)
	}
	if command != npx || len(args) != 2 || args[0] != "-y" || args[1] != "claude-agent-acp" {
		t.Fatalf("resolveImageCommand() = %q %#v, want npx fallback", command, args)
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

func TestManagedImageDoesNotFallBack(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PADDOCK_MANAGED_AGENTS_DIR", root)
	exe := "opencode"
	if runtime.GOOS == "windows" {
		exe += ".exe"
	}
	managed := filepath.Join(root, "opencode", "version", "bin", exe)
	if err := os.MkdirAll(filepath.Dir(managed), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(managed, []byte("fixture"), 0o755); err != nil {
		t.Fatal(err)
	}
	argv := []string{managed, "acp"}
	if err := validateManagedCommand("opencode", argv); err != nil {
		t.Fatal(err)
	}
	if err := validateManagedCommand("opencode", []string{managed, "run"}); err == nil {
		t.Fatal("allowed arbitrary managed argv")
	}
	if err := validateManagedCommand("opencode", []string{filepath.Join(t.TempDir(), exe), "acp"}); err == nil {
		t.Fatal("accepted executable outside managed root")
	}
	if err := os.Remove(managed); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resolveImageCommand(Image{Managed: true, Command: argv, PreferredExecutable: exe}, nil); err == nil {
		t.Fatal("missing managed executable fell back")
	}
}

func TestAgentRequestDoesNotCompleteClientPromptWithSameID(t *testing.T) {
	reply := make(chan json.RawMessage, 1)
	p := &ACPProcess{
		pending: map[int64]chan json.RawMessage{7: reply},
		subs:    make(map[chan json.RawMessage]func(json.RawMessage) bool),
	}
	events, stop := p.Subscribe()
	defer stop()
	const request = `{"jsonrpc":"2.0","id":7,"method":"session/request_permission","params":{}}`
	const response = `{"jsonrpc":"2.0","id":7,"result":{"stopReason":"end_turn"}}`
	p.readStdout(strings.NewReader(request + "\n" + response))
	select {
	case got := <-events:
		if string(got) != request {
			t.Fatalf("first broadcast = %s, want %s", got, request)
		}
	default:
		t.Fatal("agent request did not reach subscribers")
	}
	select {
	case got := <-reply:
		if string(got) != response {
			t.Fatalf("prompt completed with %s, want %s", got, response)
		}
	default:
		t.Fatal("prompt did not receive its response")
	}
}
