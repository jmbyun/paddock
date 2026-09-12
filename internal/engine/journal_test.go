package engine

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

// The journal is bounded, but not by trimming on every event once it is full:
// the trim copies everything it keeps, and at this size doing that per event
// would cost more than the events themselves. It is allowed to overshoot, and
// what matters is that it stays bounded and keeps the newest events.
func TestJournalStaysBoundedAndKeepsTheNewest(t *testing.T) {
	manager, err := NewManager(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	// The instance is a stand-in for somewhere to record events, with no
	// adapter behind it, so it is taken back out before the manager tries to
	// stop what it never started.
	defer func() {
		manager.mu.Lock()
		delete(manager.instances, "x")
		manager.mu.Unlock()
		manager.Close()
	}()
	manager.mu.Lock()
	manager.instances["x"] = &Instance{Name: "x"}
	manager.mu.Unlock()

	const total = journalLimit + journalSlack*3
	for i := 0; i < total; i++ {
		payload, _ := json.Marshal(map[string]any{"method": "session/update", "params": map[string]any{"n": i}})
		manager.recordEvent("x", payload)
	}

	manager.mu.RLock()
	held := manager.journal["x"]
	manager.mu.RUnlock()
	if len(held) < journalLimit || len(held) > journalLimit+journalSlack {
		t.Fatalf("the journal holds %d events, want between %d and %d", len(held), journalLimit, journalLimit+journalSlack)
	}
	if got := held[len(held)-1].Sequence; got != total {
		t.Fatalf("the newest event is sequence %d, want %d", got, total)
	}
	// Trimming drops from the front, so what is left is one unbroken run.
	for i := 1; i < len(held); i++ {
		if held[i].Sequence != held[i-1].Sequence+1 {
			t.Fatalf("a gap at %d: %d then %d", i, held[i-1].Sequence, held[i].Sequence)
		}
	}
	// And the window a client pages through is at least the limit deep.
	replay, _, unsubscribe, err := manager.Events("x", 0)
	if err != nil {
		t.Fatal(err)
	}
	unsubscribe()
	if len(replay) < journalLimit {
		t.Fatalf("a client can only page back through %d events", len(replay))
	}
}
