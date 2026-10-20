package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAutoRemoveStopsTheInstanceWhenItsTurnEnds(t *testing.T) {
	if os.Getenv("PADDOCK_FAKE_ACP") == "1" {
		fakeACP()
		os.Exit(0)
	}
	manager := fakeManager(t, "TestAutoRemoveStopsTheInstanceWhenItsTurnEnds")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, _, err := manager.Create(ctx, "run", CreateRequest{Name: "once", Image: "claude", CWD: t.TempDir(), AutoRemove: true}); err != nil {
		t.Fatal(err)
	}
	_, live, unsubscribe, err := manager.Events("once", 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unsubscribe()
	if _, err := manager.Enqueue("once", json.RawMessage(`{"prompt":[{"type":"text","text":"hello"}]}`), false); err != nil {
		t.Fatal(err)
	}

	var seen []string
	deadline := time.After(5 * time.Second)
	for open := true; open; {
		select {
		case event, ok := <-live:
			if !ok {
				// Stop closes followers: a client waiting for the next event of
				// an instance that is gone must not wait forever.
				open = false
				continue
			}
			seen = append(seen, string(event.Payload))
		case <-deadline:
			t.Fatalf("follower was never closed; saw %v", seen)
		}
	}
	joined := strings.Join(seen, "\n")
	if !strings.Contains(joined, `"stopReason":"end_turn"`) {
		t.Fatalf("turn event did not carry the stop reason: %s", joined)
	}
	if !strings.Contains(joined, `"reason":"finished"`) {
		t.Fatalf("auto-remove was not announced: %s", joined)
	}
	waitGone(t, manager, "once")
}

func TestAutoRemoveReapsAnInstanceNobodyAsked(t *testing.T) {
	if os.Getenv("PADDOCK_FAKE_ACP") == "1" {
		fakeACP()
		os.Exit(0)
	}
	manager := fakeManager(t, "TestAutoRemoveReapsAnInstanceNobodyAsked")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, _, err := manager.Create(ctx, "run", CreateRequest{Name: "orphan", Image: "claude", CWD: t.TempDir(), AutoRemove: true}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := manager.Create(ctx, "run", CreateRequest{Name: "kept", Image: "claude", CWD: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	// Not yet: its client may still be configuring it.
	manager.sweepAutoRemoved(time.Now())
	if len(manager.List()) != 2 {
		t.Fatal("swept an instance inside its grace period")
	}
	manager.sweepAutoRemoved(time.Now().Add(autoRemoveUnused + time.Second))
	waitGone(t, manager, "orphan")
	if list := manager.List(); len(list) != 1 || list[0].Name != "kept" {
		t.Fatalf("an ordinary instance must never be reaped: %#v", list)
	}
}

func TestAutoRemoveReapsAStalledTurn(t *testing.T) {
	if os.Getenv("PADDOCK_FAKE_ACP") == "1" {
		fakeACP()
		os.Exit(0)
	}
	manager := fakeManager(t, "TestAutoRemoveReapsAStalledTurn")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, _, err := manager.Create(ctx, "run", CreateRequest{Name: "stuck", Image: "claude", CWD: t.TempDir(), AutoRemove: true}); err != nil {
		t.Fatal(err)
	}
	// "slow" never finishes on its own: the stand-in for a turn waiting on a
	// permission prompt whose client went away.
	if _, err := manager.Enqueue("stuck", json.RawMessage(`{"prompt":[{"type":"text","text":"slow"}]}`), false); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	manager.sweepAutoRemoved(time.Now())
	if len(manager.List()) != 1 {
		t.Fatal("reaped a turn that is still active")
	}
	manager.sweepAutoRemoved(time.Now().Add(autoRemoveStalled + time.Second))
	waitGone(t, manager, "stuck")
}

func fakeManager(t *testing.T, test string) *Manager {
	t.Helper()
	t.Setenv("PADDOCK_FAKE_ACP", "1")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command, _ := json.Marshal([]string{executable, "-test.run=" + test})
	t.Setenv("PADDOCK_IMAGE_CLAUDE_COMMAND", string(command))
	manager, err := NewManager(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	return manager
}

func waitGone(t *testing.T, manager *Manager, name string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		gone := true
		for _, instance := range manager.List() {
			if instance.Name == name {
				gone = false
			}
		}
		if gone {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("instance %q was not removed", name)
}
