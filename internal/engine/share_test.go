package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fakeSharedACP is an adapter that, like codex-acp, holds several sessions in
// one process. What it says names the session it belongs to, so a test can
// tell whose journal each line reached.
func fakeSharedACP() {
	out := json.NewEncoder(os.Stdout)
	var mu sync.Mutex
	write := func(frame any) {
		mu.Lock()
		defer mu.Unlock()
		_ = out.Encode(frame)
	}
	result := func(id int64, value any) { write(map[string]any{"jsonrpc": "2.0", "id": id, "result": value}) }
	failure := func(id int64, message string) {
		write(map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": -32600, "message": message}})
	}
	update := func(session, text string) {
		write(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
			"sessionId": session, "update": map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": text}}}})
	}
	open := map[string]bool{}
	active := map[string]int64{}
	next := 0
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 1<<20), 1<<20)
	for scanner.Scan() {
		var request struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &request) != nil {
			continue
		}
		var params struct {
			SessionID  string            `json:"sessionId"`
			MCPServers []json.RawMessage `json:"mcpServers"`
			Prompt     []struct {
				Text string `json:"text"`
			} `json:"prompt"`
		}
		_ = json.Unmarshal(request.Params, &params)
		describe := func(session string) {
			update(session, fmt.Sprintf("pid:%d", os.Getpid()))
			update(session, "tmpdir:"+os.Getenv("TMPDIR"))
			update(session, "bot:"+os.Getenv("IMRS_BASE_BOT"))
			update(session, "marker:"+os.Getenv(SharedMarkerEnv))
			for _, server := range params.MCPServers {
				update(session, "mcp:"+string(server))
			}
		}
		switch request.Method {
		case "initialize":
			result(request.ID, map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"loadSession": true}})
		case "session/new":
			next++
			session := fmt.Sprintf("s%d", next)
			open[session] = true
			describe(session)
			result(request.ID, map[string]any{"sessionId": session})
		case "session/load", "session/resume":
			if open[params.SessionID] {
				failure(request.ID, "thread "+params.SessionID+" already has an active writer")
				continue
			}
			open[params.SessionID] = true
			describe(params.SessionID)
			update(params.SessionID, "history of "+params.SessionID)
			result(request.ID, map[string]any{})
		case "session/close":
			delete(open, params.SessionID)
			result(request.ID, map[string]any{})
		case "session/prompt":
			text := ""
			if len(params.Prompt) != 0 {
				text = params.Prompt[0].Text
			}
			if !open[params.SessionID] {
				failure(request.ID, "unknown session "+params.SessionID)
				continue
			}
			fmt.Fprintln(os.Stderr, "stderr during "+params.SessionID)
			switch text {
			case "die":
				os.Exit(3)
			case "slow":
				active[params.SessionID] = request.ID
				update(params.SessionID, "working:"+params.SessionID)
				continue
			case "open?":
				var sessions []string
				for session := range open {
					sessions = append(sessions, session)
				}
				sort.Strings(sessions)
				update(params.SessionID, "open:"+strings.Join(sessions, ","))
			default:
				update(params.SessionID, "answer:"+params.SessionID+":"+text)
			}
			result(request.ID, map[string]any{"stopReason": "end_turn"})
		case "session/cancel":
			if id, ok := active[params.SessionID]; ok {
				delete(active, params.SessionID)
				result(id, map[string]any{"stopReason": "cancelled"})
			}
		default:
			result(request.ID, map[string]any{"method": request.Method})
		}
	}
}

func shareTestManager(t *testing.T, test string, share bool) *Manager {
	t.Helper()
	t.Setenv("PADDOCK_FAKE_SHARED", "1")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command, _ := json.Marshal([]string{executable, "-test.run=^" + test + "$"})
	t.Setenv("PADDOCK_IMAGE_CODEX_COMMAND", string(command))
	if share {
		t.Setenv(ShareImagesEnv, "codex")
	} else {
		t.Setenv(ShareImagesEnv, "")
	}
	t.Setenv(ShareTempDirEnv, "")
	manager, err := NewManager(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = manager.Close() })
	return manager
}

func botRequest(t *testing.T, name, bot, extra string) CreateRequest {
	tmp := filepath.Join(t.TempDir(), name)
	server, _ := json.Marshal(map[string]any{"type": "stdio", "name": "imrs-base", "command": "/bin/true", "args": []string{"mcp"},
		"env": []map[string]string{{"name": "IMRS_BASE_AGENT", "value": name}, {"name": "TMPDIR", "value": "/kept/by/the/server"}}})
	web, _ := json.Marshal(map[string]any{"type": "http", "name": "web", "url": "http://127.0.0.1:1/mcp", "headers": []any{}})
	return CreateRequest{Name: name, Image: "codex", CWD: t.TempDir(), Environment: map[string]string{
		"TMPDIR": tmp, "TMP": tmp, "TEMP": tmp, "GOCACHE": tmp + "/go", "IMRS_BASE_BOT": bot, "SHARED_SETTING": extra,
	}, MCPServers: []json.RawMessage{server, web}}
}

func journalText(m *Manager, name string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var b strings.Builder
	for _, event := range m.journal[name] {
		b.Write(event.Payload)
		b.WriteByte('\n')
	}
	return b.String()
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func prompt(t *testing.T, m *Manager, name, text string) {
	t.Helper()
	params, _ := json.Marshal(map[string]any{"prompt": []map[string]string{{"type": "text", "text": text}}})
	if _, err := m.Enqueue(name, params, false); err != nil {
		t.Fatal(err)
	}
}

func idle(m *Manager, name string) bool {
	snapshot, err := m.Snapshot(name)
	return err == nil && snapshot.Turn == TurnIdle && len(snapshot.Queue) == 0
}

func turnEnded(m *Manager, name, state string) bool {
	return strings.Count(journalText(m, name), `"state":"`+state+`"`) > 0
}

func pidOf(m *Manager, name string) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if instance := m.instances[name]; instance != nil {
		return instance.PID
	}
	return 0
}

func processGone(pid int) bool {
	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}

func TestShareOneProcessSeparateSessions(t *testing.T) {
	if os.Getenv("PADDOCK_FAKE_SHARED") == "1" {
		fakeSharedACP()
		os.Exit(0)
	}
	m := shareTestManager(t, "TestShareOneProcessSeparateSessions", true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, replayA, err := m.Create(ctx, "run", botRequest(t, "alpha", "main/alpha", "same"))
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := m.Create(ctx, "run", botRequest(t, "bravo", "main/bravo", "same"))
	if err != nil {
		t.Fatal(err)
	}
	other, _, err := m.Create(ctx, "run", botRequest(t, "charlie", "main/charlie", "different"))
	if err != nil {
		t.Fatal(err)
	}
	if pidOf(m, "alpha") != pidOf(m, "bravo") || pidOf(m, "alpha") == 0 {
		t.Fatalf("alpha and bravo should share a process: %d %d", pidOf(m, "alpha"), pidOf(m, "bravo"))
	}
	if pidOf(m, "charlie") == pidOf(m, "alpha") {
		t.Fatal("an instance whose environment differs beyond the per-bot keys must not share")
	}
	if a.SessionID == b.SessionID || other.SessionID == "" {
		t.Fatalf("sessions: %s %s %s", a.SessionID, b.SessionID, other.SessionID)
	}

	// The process carries none of one bot's own keys; each session's stdio
	// MCP server carries its own, without overriding what the server set.
	replay := joinRaw(replayA)
	for _, want := range []string{"marker:1", "bot:", `\"name\":\"IMRS_BASE_BOT\",\"value\":\"main/alpha\"`, `\"value\":\"/kept/by/the/server\"`} {
		if !strings.Contains(replay, want) {
			t.Fatalf("alpha replay lacks %s:\n%s", want, replay)
		}
	}
	if strings.Contains(replay, "bot:main/alpha") || strings.Contains(replay, "tmpdir:"+botRequest(t, "alpha", "", "").Environment["TMPDIR"]) {
		t.Fatalf("the shared process must not carry alpha's own environment:\n%s", replay)
	}
	if strings.Count(replay, `\"name\":\"TMPDIR\"`) != 1 {
		t.Fatalf("the server's own TMPDIR must be kept, not duplicated:\n%s", replay)
	}
	if !strings.Contains(replay, `\"type\":\"http\"`) || strings.Contains(replay, `\"type\":\"http\",\"env\"`) {
		t.Fatalf("an http server is passed through untouched:\n%s", replay)
	}
	if text := journalText(m, "bravo"); strings.Contains(text, "main/alpha") {
		t.Fatalf("bravo's journal has alpha's session opening:\n%s", text)
	}

	// Turns run side by side, each answer in its own journal only.
	prompt(t, m, "alpha", "one")
	prompt(t, m, "bravo", "two")
	waitFor(t, "both turns", func() bool {
		return turnEnded(m, "alpha", "completed") && turnEnded(m, "bravo", "completed") && idle(m, "alpha") && idle(m, "bravo")
	})
	alpha, bravo := journalText(m, "alpha"), journalText(m, "bravo")
	if !strings.Contains(alpha, "answer:"+a.SessionID+":one") || strings.Contains(alpha, "answer:"+b.SessionID) {
		t.Fatalf("alpha journal:\n%s", alpha)
	}
	if !strings.Contains(bravo, "answer:"+b.SessionID+":two") || strings.Contains(bravo, "answer:"+a.SessionID) {
		t.Fatalf("bravo journal:\n%s", bravo)
	}
	// What the adapter writes to stderr names no session: every member sees it.
	if !strings.Contains(alpha, "stderr during "+b.SessionID) {
		t.Fatalf("process lines should reach every member:\n%s", alpha)
	}
	// An answer to one instance's request is journaled for it alone.
	if strings.Count(alpha, `"stopReason":"end_turn"}}`) != 1 || strings.Count(bravo, `"stopReason":"end_turn"}}`) != 1 {
		t.Fatalf("each answer belongs in its asker's journal only:\nalpha:\n%s\nbravo:\n%s", alpha, bravo)
	}

	// Cancelling one turn leaves the other running to its end.
	prompt(t, m, "alpha", "slow")
	waitFor(t, "alpha working", func() bool { return strings.Contains(journalText(m, "alpha"), "working:"+a.SessionID) })
	prompt(t, m, "bravo", "three")
	if err := m.CancelTurn("alpha", false); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "alpha cancelled, bravo answered", func() bool {
		return strings.Contains(journalText(m, "alpha"), `"stopReason":"cancelled"`) && strings.Contains(journalText(m, "bravo"), "answer:"+b.SessionID+":three") && idle(m, "alpha") && idle(m, "bravo")
	})
	if strings.Contains(journalText(m, "bravo"), "cancelled") {
		t.Fatalf("bravo's turn was cancelled with alpha's:\n%s", journalText(m, "bravo"))
	}

	// exec reaches only session methods, with the instance's own session.
	if _, _, err := m.Exec(ctx, "alpha", map[string]json.RawMessage{"method": json.RawMessage(`"authenticate"`), "params": json.RawMessage(`{}`)}); err == nil {
		t.Fatal("exec of a method outside session/ must be refused on a shared process")
	}
	events, done, err := m.Exec(ctx, "alpha", map[string]json.RawMessage{"method": json.RawMessage(`"session/prompt"`), "params": json.RawMessage(`{"prompt":[{"type":"text","text":"via exec"}]}`)})
	if err != nil {
		t.Fatal(err)
	}
	var streamed []string
	for collecting := true; collecting; {
		select {
		case raw, ok := <-events:
			if ok {
				streamed = append(streamed, string(raw))
			}
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			collecting = false
		}
	}
	if text := strings.Join(streamed, "\n"); !strings.Contains(text, "answer:"+a.SessionID+":via exec") || strings.Contains(text, "answer:"+b.SessionID) {
		t.Fatalf("exec stream: %s", text)
	}

	// Logs of a shared instance are its journal; there is no process to stop.
	history, temporary, err := m.Logs(ctx, "bravo")
	if err != nil || temporary != nil {
		t.Fatalf("logs: %v %v", err, temporary)
	}
	if text := joinRaw(history); !strings.Contains(text, "answer:"+b.SessionID+":two") || strings.Contains(text, "answer:"+a.SessionID) {
		t.Fatalf("bravo logs: %s", text)
	}
	if err := temporary.Stop(ctx); err != nil {
		t.Fatal(err)
	}

	// The same session cannot be opened twice in the process.
	if _, _, err := m.Create(ctx, "resume", CreateRequest{Name: "again", Image: "codex", CWD: t.TempDir(), SessionID: b.SessionID, Environment: botRequest(t, "again", "main/again", "same").Environment}); err == nil {
		t.Fatal("a session already open must not be resumed into a second instance")
	}

	// Stopping one closes its session; the process stays for the other.
	pid := pidOf(m, "bravo")
	if err := m.Stop(ctx, "alpha"); err != nil {
		t.Fatal(err)
	}
	if processGone(pid) {
		t.Fatal("the shared process went with its first instance")
	}
	prompt(t, m, "bravo", "open?")
	waitFor(t, "bravo lists open sessions", func() bool { return strings.Contains(journalText(m, "bravo"), "open:"+b.SessionID+`"`) })

	// Resumed in the same process, alpha's session comes back.
	if _, replay, err := m.Create(ctx, "resume", CreateRequest{Name: "alpha", Image: "codex", CWD: t.TempDir(), SessionID: a.SessionID, Environment: botRequest(t, "alpha", "main/alpha", "same").Environment}); err != nil {
		t.Fatal(err)
	} else if pidOf(m, "alpha") != pid || !strings.Contains(joinRaw(replay), "history of "+a.SessionID) {
		t.Fatalf("resume: pid %d want %d, replay %s", pidOf(m, "alpha"), pid, joinRaw(replay))
	}
	if err := m.Stop(ctx, "alpha"); err != nil {
		t.Fatal(err)
	}
	// The last one takes the process with it.
	if err := m.Stop(ctx, "bravo"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the shared process to exit", func() bool { return processGone(pid) })
	m.mu.RLock()
	groups := len(m.groups)
	m.mu.RUnlock()
	if groups != 1 { // charlie's
		t.Fatalf("groups left: %d", groups)
	}
}

func TestShareProcessDeathReachesEveryMember(t *testing.T) {
	if os.Getenv("PADDOCK_FAKE_SHARED") == "1" {
		fakeSharedACP()
		os.Exit(0)
	}
	m := shareTestManager(t, "TestShareProcessDeathReachesEveryMember", true)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, name := range []string{"alpha", "bravo"} {
		if _, _, err := m.Create(ctx, "run", botRequest(t, name, "main/"+name, "same")); err != nil {
			t.Fatal(err)
		}
	}
	pid := pidOf(m, "alpha")
	prompt(t, m, "alpha", "die")
	waitFor(t, "both told the process exited", func() bool {
		return strings.Contains(journalText(m, "alpha"), `"state":"exited"`) && strings.Contains(journalText(m, "bravo"), `"state":"exited"`)
	})
	waitFor(t, "alpha's turn to fail", func() bool { return turnEnded(m, "alpha", "failed") })
	// The next instance starts a process of its own rather than joining the
	// dead one.
	if _, _, err := m.Create(ctx, "run", botRequest(t, "charlie", "main/charlie", "same")); err != nil {
		t.Fatal(err)
	}
	if got := pidOf(m, "charlie"); got == pid || got == 0 {
		t.Fatalf("charlie joined a dead process: %d", got)
	}
	// Stopping the instances of the dead process is still fine.
	for _, name := range []string{"alpha", "bravo"} {
		if err := m.Stop(ctx, name); err != nil {
			t.Fatalf("stop %s: %v", name, err)
		}
	}
}

func TestShareOffKeepsOneProcessEach(t *testing.T) {
	if os.Getenv("PADDOCK_FAKE_SHARED") == "1" {
		fakeSharedACP()
		os.Exit(0)
	}
	m := shareTestManager(t, "TestShareOffKeepsOneProcessEach", false)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, replay, err := m.Create(ctx, "run", botRequest(t, "alpha", "main/alpha", "same"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.Create(ctx, "run", botRequest(t, "bravo", "main/bravo", "same")); err != nil {
		t.Fatal(err)
	}
	if pidOf(m, "alpha") == pidOf(m, "bravo") {
		t.Fatal("with sharing off every instance has its own process")
	}
	text := joinRaw(replay)
	if !strings.Contains(text, "bot:main/alpha") || strings.Contains(text, "marker:1") || strings.Contains(text, `IMRS_BASE_BOT\",\"value`) {
		t.Fatalf("with sharing off the environment goes to the process as before, and MCP servers are untouched:\n%s", text)
	}
	m.mu.RLock()
	shared := m.instances["alpha"].group != nil
	m.mu.RUnlock()
	if shared || a.SessionID != "s1" {
		t.Fatalf("alpha: shared=%v session=%s", shared, a.SessionID)
	}
	if _, _, err := m.Exec(ctx, "alpha", map[string]json.RawMessage{"method": json.RawMessage(`"authenticate"`), "params": json.RawMessage(`{}`)}); err != nil {
		t.Fatalf("exec of any method stays allowed on an unshared process: %v", err)
	}
}

func TestShareKeyAndInstanceEnvironment(t *testing.T) {
	m := &Manager{share: map[string]bool{"codex": true}}
	base := map[string]string{"A": "1", "TMPDIR": "/t/a", "IMRS_BASE_BOT": "main/a", "GOCACHE": "/g/a", "CLAUDE_CODE_TMPDIR": "/c/a"}
	other := map[string]string{"A": "1", "TMPDIR": "/t/b", "IMRS_BASE_BOT": "main/b"}
	k1, ok1 := m.shareKey(CreateRequest{Image: "codex", Environment: base})
	k2, ok2 := m.shareKey(CreateRequest{Image: "codex", Environment: other})
	k3, _ := m.shareKey(CreateRequest{Image: "codex", Environment: map[string]string{"A": "2"}})
	if !ok1 || !ok2 || k1 != k2 || k1 == k3 {
		t.Fatalf("keys: %q %q %q", k1, k2, k3)
	}
	if _, ok := m.shareKey(CreateRequest{Image: "claude", Environment: base}); ok {
		t.Fatal("an image not named does not share")
	}
	t.Setenv(ShareTempDirEnv, "/shared/tmp")
	env := sharedEnvironment(base)
	if env["TMPDIR"] != "/shared/tmp" || env["TMP"] != "/shared/tmp" || env["IMRS_BASE_BOT"] != "" || env["GOCACHE"] != "" || env["A"] != "1" || env[SharedMarkerEnv] != "1" {
		t.Fatalf("shared environment: %v", env)
	}
	stdio := json.RawMessage(`{"name":"x","command":"/bin/x","args":[],"env":[{"name":"TMPDIR","value":"/own"}]}`)
	bare := json.RawMessage(`{"name":"y","command":"/bin/y","args":[]}`)
	http := json.RawMessage(`{"type":"http","name":"z","url":"http://x"}`)
	odd := json.RawMessage(`{"name":"w","command":"/bin/w","env":{"not":"a list"}}`)
	got := withInstanceEnvironment([]json.RawMessage{stdio, bare, http, odd}, base)
	if len(got) != 4 || string(got[2]) != string(http) || string(got[3]) != string(odd) {
		t.Fatalf("passthrough: %s", joinRaw(got))
	}
	var first, second struct {
		Env []map[string]string `json:"env"`
	}
	_ = json.Unmarshal(got[0], &first)
	_ = json.Unmarshal(got[1], &second)
	values := func(env []map[string]string) map[string]string {
		out := map[string]string{}
		for _, entry := range env {
			out[entry["name"]] = entry["value"]
		}
		return out
	}
	if v := values(first.Env); v["TMPDIR"] != "/own" || v["IMRS_BASE_BOT"] != "main/a" || v["GOCACHE"] != "/g/a" || v["A"] != "" || len(first.Env) != 4 {
		t.Fatalf("stdio with env: %v", first.Env)
	}
	if v := values(second.Env); v["TMPDIR"] != "/t/a" || v["CLAUDE_CODE_TMPDIR"] != "/c/a" || len(second.Env) != 4 {
		t.Fatalf("stdio without env: %v", second.Env)
	}
	if out := withInstanceEnvironment([]json.RawMessage{stdio}, map[string]string{"A": "1"}); string(out[0]) != string(stdio) {
		t.Fatal("no per-instance keys, nothing to add")
	}
}
