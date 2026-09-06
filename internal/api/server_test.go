package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"gitlab.com/jmbyun/paddock/internal/engine"
)

func journal(sequences ...uint64) []engine.JournalEvent {
	events := make([]engine.JournalEvent, 0, len(sequences))
	for _, sequence := range sequences {
		events = append(events, engine.JournalEvent{Sequence: sequence})
	}
	return events
}

func sequences(events []engine.JournalEvent) []uint64 {
	got := make([]uint64, 0, len(events))
	for _, event := range events {
		got = append(got, event.Sequence)
	}
	return got
}

func TestPageEvents(t *testing.T) {
	full := journal(1, 2, 3, 4, 5, 6, 7, 8)
	for _, test := range []struct {
		name   string
		before uint64
		limit  int
		want   []uint64
	}{
		{name: "unpaged returns everything", want: []uint64{1, 2, 3, 4, 5, 6, 7, 8}},
		{name: "limit keeps the newest", limit: 3, want: []uint64{6, 7, 8}},
		{name: "limit past the end is the whole journal", limit: 99, want: []uint64{1, 2, 3, 4, 5, 6, 7, 8}},
		{name: "before is exclusive", before: 6, limit: 2, want: []uint64{4, 5}},
		{name: "before walks to the start", before: 3, limit: 5, want: []uint64{1, 2}},
		{name: "before the first sequence is empty", before: 1, limit: 5, want: []uint64{}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := sequences(pageEvents(full, test.before, test.limit))
			if len(got) != len(test.want) {
				t.Fatalf("got %v, want %v", got, test.want)
			}
			for i := range got {
				if got[i] != test.want[i] {
					t.Fatalf("got %v, want %v", got, test.want)
				}
			}
		})
	}
	// Paging must never disturb the journal it reads from.
	if len(full) != 8 || full[0].Sequence != 1 {
		t.Fatalf("pageEvents mutated its input: %v", sequences(full))
	}
}

// TestSessionsHandler covers the route a client uses to offer a previous
// conversation: the query has to reach the scanner, and an image with no
// readable history has to come back as a client error rather than an empty list
// that looks like the account has never run one.
func TestSessionsHandler(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(root, "claude"))
	t.Setenv("CODEX_HOME", filepath.Join(root, "codex"))
	transcript := filepath.Join(root, "claude", "projects", "-tmp-one", "session-a.jsonl")
	if err := os.MkdirAll(filepath.Dir(transcript), 0o700); err != nil {
		t.Fatal(err)
	}
	record := `{"type":"user","cwd":"/tmp/one","message":{"role":"user","content":"a previous conversation"}}` + "\n"
	if err := os.WriteFile(transcript, []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}

	manager, err := engine.NewManager(filepath.Join(root, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	server := httptest.NewServer(handler(manager))
	defer server.Close()

	response, err := http.Get(server.URL + "/v1/sessions?cwd=/tmp/one&image=claude&image=codex")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	var sessions []engine.Session
	if err := json.NewDecoder(response.Body).Decode(&sessions); err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].SessionID != "session-a" || sessions[0].Image != "claude" {
		t.Fatalf("unexpected sessions: %#v", sessions)
	}
	if sessions[0].LoadSession != nil {
		t.Fatalf("no instance has run, so the capability is not known yet: %#v", sessions[0])
	}

	elsewhere, err := http.Get(server.URL + "/v1/sessions?cwd=/tmp/two&image=claude&image=codex")
	if err != nil {
		t.Fatal(err)
	}
	defer elsewhere.Body.Close()
	var none []engine.Session
	if err := json.NewDecoder(elsewhere.Body).Decode(&none); err != nil {
		t.Fatal(err)
	}
	if len(none) != 0 {
		t.Fatalf("the cwd filter did not reach the scanner: %#v", none)
	}

	// opencode answers over ACP, which ACP scopes to a working directory. Asked
	// for by name without one, the caller gets the reason rather than a list
	// that would read as "no previous conversations".
	unscoped, err := http.Get(server.URL + "/v1/sessions?image=opencode")
	if err != nil {
		t.Fatal(err)
	}
	defer unscoped.Body.Close()
	if unscoped.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected a client error, got %s", unscoped.Status)
	}
}
