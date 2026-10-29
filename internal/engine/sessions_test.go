package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeHistory(t *testing.T, path string, modified time.Time, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
}

// historyStores points the scanners at fixtures through the agents' own
// configuration variables, which is the same lever a real account has.
func historyStores(t *testing.T) (claude string, codex string) {
	t.Helper()
	root := t.TempDir()
	claude, codex = filepath.Join(root, "claude"), filepath.Join(root, "codex")
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	t.Setenv("CODEX_HOME", codex)
	return claude, codex
}

// sessionManager is the entry point the API uses. The images that answer over
// ACP are pointed at nothing, so they drop out of every listing here instead of
// asking whatever agents the machine running the tests has installed.
func sessionManager(t *testing.T) *Manager {
	t.Helper()
	t.Setenv("PADDOCK_IMAGE_OPENCODE_COMMAND", `["/nonexistent/opencode"]`)
	t.Setenv("PADDOCK_IMAGE_ANTIGRAVITY_COMMAND", `["/nonexistent/agy_acp_server"]`)
	manager, err := NewManager(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	return manager
}

func listSessions(t *testing.T, query SessionQuery) []Session {
	t.Helper()
	sessions, err := sessionManager(t).Sessions(context.Background(), query)
	if err != nil {
		t.Fatal(err)
	}
	return sessions
}

func TestListSessionsReadsBothStores(t *testing.T) {
	claude, codex := historyStores(t)
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

	// The agent's own title wins over the opening prompt.
	writeHistory(t, filepath.Join(claude, "projects", "-tmp-one", "session-a.jsonl"), base.Add(3*time.Hour),
		`{"type":"queue-operation","operation":"enqueue"}`,
		`{"type":"user","isSidechain":false,"cwd":"/tmp/one","timestamp":"2026-03-01T09:00:00Z","message":{"role":"user","content":[{"type":"text","text":"first prompt"}]}}`,
		`{"type":"ai-title","aiTitle":"A better title"}`,
	)
	// Without a title record, the opening prompt stands in for one, and a
	// sidechain turn is not the user speaking.
	writeHistory(t, filepath.Join(claude, "projects", "-tmp-two", "session-b.jsonl"), base.Add(2*time.Hour),
		`{"type":"user","isSidechain":true,"cwd":"/tmp/two","message":{"role":"user","content":[{"type":"text","text":"subagent noise"}]}}`,
		`{"type":"user","isSidechain":false,"cwd":"/tmp/two","timestamp":"2026-03-01T08:00:00Z","message":{"role":"user","content":[{"type":"tool_result","text":"ignored"},{"type":"text","text":"  the   real  prompt "}]}}`,
	)
	writeHistory(t, filepath.Join(codex, "sessions", "2026", "03", "01", "rollout-2026-03-01T07-00-00-session-c.jsonl"), base.Add(time.Hour),
		`{"type":"session_meta","payload":{"session_id":"session-c","cwd":"/tmp/three","timestamp":"2026-03-01T07:00:00Z"}}`,
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<environment_context>injected</environment_context>"}]}}`,
		`{"type":"event_msg","payload":{"type":"user_message","message":"codex prompt"}}`,
	)

	sessions := listSessions(t, SessionQuery{})
	if len(sessions) != 3 {
		t.Fatalf("expected three sessions, got %#v", sessions)
	}
	if sessions[0].SessionID != "session-a" || sessions[0].Title != "A better title" || sessions[0].Image != "claude" {
		t.Fatalf("newest session is wrong: %#v", sessions[0])
	}
	if sessions[0].CWD != "/tmp/one" || !sessions[0].CreatedAt.Equal(time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)) {
		t.Fatalf("claude metadata is wrong: %#v", sessions[0])
	}
	if sessions[1].Title != "the real prompt" {
		t.Fatalf("the opening prompt should stand in for a title: %#v", sessions[1])
	}
	if sessions[2].SessionID != "session-c" || sessions[2].Title != "codex prompt" || sessions[2].Image != "codex" {
		t.Fatalf("codex session is wrong: %#v", sessions[2])
	}
	if sessions[2].CWD != "/tmp/three" {
		t.Fatalf("codex cwd is wrong: %#v", sessions[2])
	}
}

func TestListSessionsFilters(t *testing.T) {
	claude, codex := historyStores(t)
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	writeHistory(t, filepath.Join(claude, "projects", "-tmp-one", "keep.jsonl"), base,
		`{"type":"user","cwd":"/tmp/one","message":{"role":"user","content":"kept"}}`,
	)
	writeHistory(t, filepath.Join(claude, "projects", "-tmp-two", "drop.jsonl"), base.Add(time.Hour),
		`{"type":"user","cwd":"/tmp/two","message":{"role":"user","content":"dropped"}}`,
	)
	writeHistory(t, filepath.Join(codex, "sessions", "2026", "03", "01", "rollout-x-session-c.jsonl"), base.Add(2*time.Hour),
		`{"type":"session_meta","payload":{"session_id":"session-c","cwd":"/tmp/one"}}`,
		`{"type":"event_msg","payload":{"type":"user_message","message":"codex in one"}}`,
	)

	// A trailing separator is the same directory, and the filter is not the
	// place to be fussy about how a client spelled it.
	byDirectory := listSessions(t, SessionQuery{CWD: "/tmp/one/"})
	if len(byDirectory) != 2 {
		t.Fatalf("expected both sessions in /tmp/one, got %#v", byDirectory)
	}

	byImage := listSessions(t, SessionQuery{Images: []string{"claude"}})
	if len(byImage) != 2 || byImage[0].Image != "claude" {
		t.Fatalf("expected only claude sessions, got %#v", byImage)
	}

	limited := listSessions(t, SessionQuery{Limit: 1})
	if len(limited) != 1 || limited[0].SessionID != "session-c" {
		t.Fatalf("a limit should keep the newest: %#v", limited)
	}

	// opencode can only answer for a working directory, and asking for it by
	// name is asking to be told why it cannot.
	if _, err := sessionManager(t).Sessions(context.Background(), SessionQuery{Images: []string{"opencode"}}); err == nil {
		t.Fatal("listing opencode without a cwd should say what is missing")
	}
	// Named alongside others, an image that cannot answer drops out quietly
	// rather than costing the images that can.
	mixed, err := sessionManager(t).Sessions(context.Background(), SessionQuery{Images: []string{"claude", "opencode"}, CWD: "/tmp/one"})
	if err != nil {
		t.Fatalf("one silent image should not fail the listing: %v", err)
	}
	if len(mixed) != 1 || mixed[0].Image != "claude" {
		t.Fatalf("expected the claude session alone: %#v", mixed)
	}
}

func TestListSessionsSkipsUnusableTranscripts(t *testing.T) {
	claude, codex := historyStores(t)
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	// Started and never prompted: nothing a picker could offer.
	writeHistory(t, filepath.Join(codex, "sessions", "2026", "03", "01", "rollout-x-empty.jsonl"), base,
		`{"type":"session_meta","payload":{"session_id":"empty","cwd":"/tmp/one"}}`,
	)
	writeHistory(t, filepath.Join(claude, "projects", "-tmp-one", "broken.jsonl"), base,
		`not json at all`,
		`{"type":"user","message":{"role":"user","content":"no cwd anywhere"}}`,
	)
	if sessions := listSessions(t, SessionQuery{}); len(sessions) != 0 {
		t.Fatalf("expected nothing offerable, got %#v", sessions)
	}
}

// TestListSessionsStopsAtTheByteBudget pins the bound that keeps a filtered
// query off every transcript an account owns. Each fixture is larger than the
// per-file cap, so the budget runs out long before the files do.
func TestListSessionsStopsAtTheByteBudget(t *testing.T) {
	claude, _ := historyStores(t)
	padding := strings.Repeat("x", sessionHeadBytes)
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for index := 0; index < (sessionScanBytes/sessionHeadBytes)+4; index++ {
		writeHistory(t, filepath.Join(claude, "projects", "-tmp-one", string(rune('a'+index%26))+strings.Repeat("z", index)+".jsonl"), base,
			`{"type":"padding","note":"`+padding+`"}`,
			`{"type":"user","cwd":"/tmp/one","message":{"role":"user","content":"unreachable"}}`,
		)
	}
	sessions := listSessions(t, SessionQuery{CWD: "/tmp/other"})
	if len(sessions) != 0 {
		t.Fatalf("no fixture sits in the filtered directory: %#v", sessions)
	}
}

// TestFakeListingAgent is not a test. Run as a child with PADDOCK_FAKE_LISTING=1
// it is an ACP agent that knows one session in whatever directory it is asked
// about, which is all a listing needs of it.
func TestFakeListingAgent(t *testing.T) {
	if os.Getenv("PADDOCK_FAKE_LISTING") != "1" {
		return
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var request struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
			Params struct {
				CWD string `json:"cwd"`
			} `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &request) != nil {
			continue
		}
		var result any
		switch request.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"loadSession": true}}
		case "session/list":
			result = map[string]any{"sessions": []map[string]any{{
				"sessionId": "listed-1",
				"cwd":       request.Params.CWD,
				"title":     "antigravity prompt",
				"updatedAt": "2026-01-02T03:04:05Z",
			}}}
		default:
			continue
		}
		reply, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": request.ID, "result": result})
		fmt.Println(string(reply))
	}
	os.Exit(0)
}

func TestListSessionsAsksAntigravityOverACP(t *testing.T) {
	historyStores(t)
	manager := sessionManager(t)
	argv, _ := json.Marshal([]string{os.Args[0], "-test.run=^TestFakeListingAgent$"})
	t.Setenv("PADDOCK_IMAGE_ANTIGRAVITY_COMMAND", string(argv))
	t.Setenv("PADDOCK_FAKE_LISTING", "1")
	cwd := t.TempDir()

	sessions, err := manager.Sessions(context.Background(), SessionQuery{CWD: cwd})
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 {
		t.Fatalf("expected the one antigravity session: %#v", sessions)
	}
	listed := sessions[0]
	if listed.Image != "antigravity" || listed.SessionID != "listed-1" || listed.CWD != cwd || listed.Title != "antigravity prompt" {
		t.Fatalf("unexpected session: %#v", listed)
	}
	if listed.LoadSession == nil || !*listed.LoadSession {
		t.Fatalf("the agent's loadSession answer should come with it: %#v", listed)
	}

	// Like opencode, it can only answer for a directory.
	if _, err := manager.Sessions(context.Background(), SessionQuery{Images: []string{"antigravity"}}); err == nil {
		t.Fatal("listing antigravity without a cwd should say what is missing")
	}
}
