package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// What npm printed when a stale retired copy blocked the update.
func npmENOTEMPTY(root string) []string {
	return []string{
		"npm error code ENOTEMPTY",
		"npm error syscall rename",
		"npm error path " + root + "/@anthropic-ai/claude-agent-sdk-linux-x64",
		"npm error dest " + root + "/@anthropic-ai/.claude-agent-sdk-linux-x64-O7bK3MST",
		"npm error errno -39",
		"npm error ENOTEMPTY: directory not empty, rename '" + root + "/@anthropic-ai/claude-agent-sdk-linux-x64' -> '" + root + "/@anthropic-ai/.claude-agent-sdk-linux-x64-O7bK3MST'",
	}
}

func TestCorruptNpxCachesFindsTheCache(t *testing.T) {
	root := "/home/someone/.npm/_npx/d820eb7d96bc2600/node_modules"
	got := corruptNpxCaches(npmENOTEMPTY(root))
	if len(got) != 1 || got[0] != root {
		t.Fatalf("got %q", got)
	}
	if got := corruptNpxCaches([]string{"npm error code E404", "npm error path " + root + "/x"}); got != nil {
		t.Fatalf("another npm error was taken for a broken cache: %q", got)
	}
}

func TestClearRetiredNpxCopies(t *testing.T) {
	root := filepath.Join(t.TempDir(), "_npx", "abc", "node_modules")
	old := time.Now().Add(-time.Hour)
	mk := func(rel string, age time.Time) string {
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "file"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, age, age); err != nil {
			t.Fatal(err)
		}
		return path
	}
	staleTop := mk(".encodeurl-L3kofOHJ", old)
	staleScoped := mk("@anthropic-ai/.claude-agent-sdk-linux-x64-O7bK3MST", old)
	young := mk("@anthropic-ai/.claude-agent-sdk-EJwJ1etu", time.Now())
	live := mk("@anthropic-ai/claude-agent-sdk-linux-x64", old)
	bin := mk(".bin", old)
	hidden := mk(".package-lock-dir", old)

	if n := clearRetiredNpxCopies(root, time.Now()); n != 2 {
		t.Fatalf("removed %d, want 2", n)
	}
	for _, gone := range []string{staleTop, staleScoped} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Fatalf("%s is still there", gone)
		}
	}
	for _, kept := range []string{young, live, bin, hidden} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("%s was removed", kept)
		}
	}

	elsewhere := filepath.Join(t.TempDir(), "node_modules")
	if err := os.MkdirAll(filepath.Join(elsewhere, ".thing-ABCDEFGH"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(filepath.Join(elsewhere, ".thing-ABCDEFGH"), old, old)
	if n := clearRetiredNpxCopies(elsewhere, time.Now()); n != 0 {
		t.Fatal("cleared a node_modules outside an npx cache")
	}
}

// The adapter here behaves like `npx -y` on a cache npm can no longer update:
// while the stale copy is there it reports ENOTEMPTY and exits 217, and once
// it is gone it starts normally.
func TestCreateRecoversFromABrokenNpxCache(t *testing.T) {
	if root := os.Getenv("PADDOCK_FAKE_NPX_ROOT"); root != "" {
		if _, err := os.Stat(filepath.Join(root, "@anthropic-ai", ".claude-agent-sdk-linux-x64-O7bK3MST")); err == nil {
			for _, line := range npmENOTEMPTY(root) {
				fmt.Fprintln(os.Stderr, line)
			}
			os.Exit(217)
		}
		fakeACP()
		os.Exit(0)
	}
	root := filepath.Join(t.TempDir(), "_npx", "d820eb7d96bc2600", "node_modules")
	stale := filepath.Join(root, "@anthropic-ai", ".claude-agent-sdk-linux-x64-O7bK3MST")
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour)
	_ = os.Chtimes(stale, old, old)

	t.Setenv("PADDOCK_FAKE_NPX_ROOT", root)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command, _ := json.Marshal([]string{executable, "-test.run=TestCreateRecoversFromABrokenNpxCache"})
	t.Setenv("PADDOCK_IMAGE_CLAUDE_COMMAND", string(command))

	manager, err := NewManager(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	instance, _, err := manager.Create(ctx, "run", CreateRequest{Name: "test", Image: "claude", CWD: t.TempDir()})
	if err != nil {
		t.Fatalf("create did not recover: %v", err)
	}
	if instance.SessionID != "session-1" {
		t.Fatalf("unexpected instance %#v", instance)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("the stale copy is still there")
	}
}
