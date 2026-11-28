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

func TestManagerLifecycle(t *testing.T) {
	if os.Getenv("PADDOCK_FAKE_ACP") == "1" {
		fakeACP()
		os.Exit(0)
	}
	t.Setenv("PADDOCK_FAKE_ACP", "1")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command, _ := json.Marshal([]string{executable, "-test.run=TestManagerLifecycle"})
	t.Setenv("PADDOCK_IMAGE_CLAUDE_COMMAND", string(command))

	manager, err := NewManager(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	instance, replay, err := manager.Create(ctx, "run", CreateRequest{Name: "test", Image: "claude", CWD: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if instance.SessionID != "session-1" {
		t.Fatalf("unexpected create result: %#v replay=%d", instance, len(replay))
	}
	if err := manager.CancelTurn("test", false); err != nil {
		t.Fatalf("cancelling an idle instance must be a no-op: %v", err)
	}

	frame := map[string]json.RawMessage{
		"method": json.RawMessage(`"session/prompt"`),
		"params": json.RawMessage(`{"prompt":[{"type":"text","text":"hello"}]}`),
	}
	events, done, err := manager.Exec(ctx, "test", frame)
	if err != nil {
		t.Fatal(err)
	}
	var streamed []string
loop:
	for {
		select {
		case raw, ok := <-events:
			if !ok {
				events = nil
				continue
			}
			streamed = append(streamed, string(raw))
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			break loop
		}
	}
	if !strings.Contains(strings.Join(streamed, "\n"), "agent_message_chunk") {
		t.Fatalf("prompt stream did not include agent message: %v", streamed)
	}

	history, temporary, err := manager.Logs(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	_ = temporary.Stop(ctx)
	joined := make([]string, len(history))
	for i := range history {
		joined[i] = string(history[i])
	}
	if text := strings.Join(joined, "\n"); !strings.Contains(text, "user_message_chunk") || !strings.Contains(text, "agent_message_chunk") {
		t.Fatalf("history did not replay both roles: %s", text)
	}

	if err := manager.Stop(ctx, "test"); err != nil {
		t.Fatal(err)
	}
	if got := manager.List(); len(got) != 0 {
		t.Fatalf("stopped instance remained active: %#v", got)
	}
}

func TestManagerQueueInterruptAndPendingRequest(t *testing.T) {
	if os.Getenv("PADDOCK_FAKE_ACP") == "1" {
		fakeACP()
		os.Exit(0)
	}
	t.Setenv("PADDOCK_FAKE_ACP", "1")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command, _ := json.Marshal([]string{executable, "-test.run=TestManagerQueueInterruptAndPendingRequest"})
	t.Setenv("PADDOCK_IMAGE_CLAUDE_COMMAND", string(command))
	manager, err := NewManager(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, _, err := manager.Create(ctx, "run", CreateRequest{Name: "queue", Image: "claude", CWD: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	slow := json.RawMessage(`{"prompt":[{"type":"text","text":"slow"}]}`)
	if _, err := manager.Enqueue("queue", slow, false); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for {
		snapshot, _ := manager.Snapshot("queue")
		if snapshot.Turn == TurnRunning {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("slow turn did not start")
		}
		time.Sleep(5 * time.Millisecond)
	}
	rawPrompt := map[string]json.RawMessage{"method": json.RawMessage(`"session/prompt"`), "params": slow}
	if _, _, err := manager.Exec(ctx, "queue", rawPrompt); err == nil {
		t.Fatal("raw prompt overlapped a queued prompt")
	}
	next := json.RawMessage(`{"prompt":[{"type":"text","text":"permission"}]}`)
	if _, err := manager.Enqueue("queue", next, true); err != nil {
		t.Fatal(err)
	}
	if err := manager.waitForIdle(ctx, "queue"); err != nil {
		t.Fatal(err)
	}
	snapshot, err := manager.Snapshot("queue")
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshot.Queue) != 0 || snapshot.Turn != TurnIdle {
		t.Fatalf("queue did not drain: %#v", snapshot)
	}
	if len(snapshot.PendingRequests) != 1 {
		t.Fatalf("permission request was not retained: %#v", snapshot.PendingRequests)
	}
	response := map[string]json.RawMessage{"id": json.RawMessage(`"permission-1"`), "result": json.RawMessage(`{"outcome":{"outcome":"selected","optionId":"allow_once"}}`)}
	if err := manager.Respond("queue", response); err != nil {
		t.Fatal(err)
	}
	snapshot, _ = manager.Snapshot("queue")
	if len(snapshot.PendingRequests) != 0 {
		t.Fatalf("answered permission remained pending: %#v", snapshot.PendingRequests)
	}
	// Every client watching the instance sees the same prompt, so two of them
	// can answer it at once. The second answer must not reach the agent, or it
	// silently overrides the first.
	rejection := map[string]json.RawMessage{"id": json.RawMessage(`"permission-1"`), "result": json.RawMessage(`{"outcome":{"outcome":"selected","optionId":"reject_once"}}`)}
	if err := manager.Respond("queue", rejection); err != nil {
		t.Fatalf("answering an already-answered request must be a no-op: %v", err)
	}
	events, _, unsubscribe, err := manager.Events("queue", 0)
	if err != nil {
		t.Fatal(err)
	}
	unsubscribe()
	joined := ""
	for _, event := range events {
		joined += string(event.Payload) + "\n"
	}
	if !strings.Contains(joined, `"state":"cancelling"`) || !strings.Contains(joined, "permission") {
		t.Fatalf("journal missed turn state or permission: %s", joined)
	}
	if answers := strings.Count(joined, `"state":"answered"`); answers != 1 {
		t.Fatalf("permission was answered %d times: %s", answers, joined)
	}
	// Agents are not required to echo a new turn back, so the enqueued event is
	// the only record of the prompt a reloading client can rebuild from.
	if !strings.Contains(joined, `"action":"enqueued"`) || !strings.Contains(joined, `"text":"slow"`) {
		t.Fatalf("journal missed the enqueued prompt: %s", joined)
	}

	// A disconnected Exec client must not release the adapter's prompt slot.
	clientCtx, disconnect := context.WithCancel(ctx)
	defer disconnect()
	eventsForExec, done, err := manager.Exec(clientCtx, "queue", rawPrompt)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case frame := <-eventsForExec:
		if !strings.Contains(string(frame), "working") {
			t.Fatalf("unexpected raw prompt event: %s", frame)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	disconnect()
	if _, err := manager.Enqueue("queue", next, false); err != nil {
		t.Fatal(err)
	}
	snapshot, _ = manager.Snapshot("queue")
	if len(snapshot.Queue) != 1 {
		t.Fatalf("queued prompt started while the adapter still had an active raw prompt: %#v", snapshot)
	}
	if err := manager.instances["queue"].process.Write(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/cancel",
		"params":  map[string]string{"sessionId": "session-1"},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := manager.waitForIdle(ctx, "queue"); err != nil {
		t.Fatal(err)
	}
	snapshot, _ = manager.Snapshot("queue")
	if len(snapshot.Queue) != 0 || len(snapshot.PendingRequests) != 1 {
		t.Fatalf("queued prompt did not run after the adapter answered: %#v", snapshot)
	}
}

func TestManagerAutoApprovePermission(t *testing.T) {
	if os.Getenv("PADDOCK_FAKE_ACP") == "1" {
		fakeACP()
		os.Exit(0)
	}
	t.Setenv("PADDOCK_FAKE_ACP", "1")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command, _ := json.Marshal([]string{executable, "-test.run=TestManagerAutoApprovePermission"})
	t.Setenv("PADDOCK_IMAGE_CLAUDE_COMMAND", string(command))
	manager, err := NewManager(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, _, err := manager.Create(ctx, "run", CreateRequest{Name: "yolo", Image: "claude", CWD: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	snapshot, err := manager.SetAutoApprove("yolo", true)
	if err != nil {
		t.Fatal(err)
	}
	if !snapshot.AutoApprove {
		t.Fatal("snapshot did not report auto-approve")
	}

	prompt := json.RawMessage(`{"prompt":[{"type":"text","text":"permission"}]}`)
	if _, err := manager.Enqueue("yolo", prompt, false); err != nil {
		t.Fatal(err)
	}
	if err := manager.waitForIdle(ctx, "yolo"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		snapshot, _ = manager.Snapshot("yolo")
		if len(snapshot.PendingRequests) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("permission was not auto-approved: %#v", snapshot.PendingRequests)
		}
		time.Sleep(5 * time.Millisecond)
	}
	events, _, unsubscribe, err := manager.Events("yolo", 0)
	if err != nil {
		t.Fatal(err)
	}
	unsubscribe()
	joined := ""
	for _, event := range events {
		joined += string(event.Payload) + "\n"
	}
	if !strings.Contains(joined, `"state":"approved"`) || !strings.Contains(joined, `"optionId":"allow_once"`) {
		t.Fatalf("journal missed the auto-approval: %s", joined)
	}

	// An agent whose options we cannot classify must fall through to a human.
	opaque := json.RawMessage(`{"prompt":[{"type":"text","text":"opaque"}]}`)
	if _, err := manager.Enqueue("yolo", opaque, false); err != nil {
		t.Fatal(err)
	}
	if err := manager.waitForIdle(ctx, "yolo"); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for {
		snapshot, _ = manager.Snapshot("yolo")
		if len(snapshot.PendingRequests) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("unrecognised options should stay pending: %#v", snapshot.PendingRequests)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func fakeACP() {
	scanner := bufio.NewScanner(os.Stdin)
	var activePromptID int64
	for scanner.Scan() {
		var request struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(scanner.Bytes(), &request) != nil {
			continue
		}
		switch request.Method {
		case "initialize":
			fakeResult(request.ID, map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"loadSession": os.Getenv("PADDOCK_FAKE_NO_LOAD") != "1"}})
		case "session/new":
			fakeMCPServers(request.Params)
			fakeResult(request.ID, map[string]any{"sessionId": "session-1"})
		case "session/load":
			fakeMCPServers(request.Params)
			fakeUpdate("user_message_chunk", "old question")
			fakeUpdate("agent_message_chunk", "old answer")
			fakeResult(request.ID, map[string]any{})
		case "session/resume":
			fakeResult(request.ID, map[string]any{})
		case "session/prompt":
			var params struct {
				SessionID string `json:"sessionId"`
				Prompt    []struct {
					Text string `json:"text"`
				} `json:"prompt"`
			}
			_ = json.Unmarshal(request.Params, &params)
			text := ""
			if len(params.Prompt) != 0 {
				text = params.Prompt[0].Text
			}
			if text == "slow" {
				activePromptID = request.ID
				fakeUpdate("agent_message_chunk", "working")
				continue
			}
			if text == "permission" {
				data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "permission-1", "method": "session/request_permission", "params": map[string]any{
					"toolCall": map[string]any{"title": "Permission"},
					"options": []map[string]any{
						{"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"},
						{"optionId": "reject_once", "name": "Reject", "kind": "reject_once"},
					},
				}})
				fmt.Println(string(data))
			}
			if text == "opaque" {
				data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": "permission-2", "method": "session/request_permission", "params": map[string]any{
					"toolCall": map[string]any{"title": "Opaque"},
					"options":  []map[string]any{{"optionId": "xyzzy", "name": "Frobnicate"}},
				}})
				fmt.Println(string(data))
			}
			if params.SessionID == "session-1" {
				fakeUpdate("agent_message_chunk", "answer")
			}
			fakeResult(request.ID, map[string]any{"stopReason": "end_turn"})
		case "session/cancel":
			if activePromptID != 0 {
				fakeResult(activePromptID, map[string]any{"stopReason": "cancelled"})
				activePromptID = 0
			}
		default:
			fakeResult(request.ID, map[string]any{})
		}
	}
}

// fakeMCPServers reports the servers the daemon declared, so a test can assert
// on what the agent was actually told rather than on what was requested.
func fakeMCPServers(params json.RawMessage) {
	var declared struct {
		MCPServers []struct {
			Name string `json:"name"`
		} `json:"mcpServers"`
	}
	_ = json.Unmarshal(params, &declared)
	for _, server := range declared.MCPServers {
		fakeUpdate("agent_message_chunk", "mcp:"+server.Name)
	}
}

func fakeResult(id int64, result any) {
	data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	fmt.Println(string(data))
}

func fakeUpdate(kind, text string) {
	data, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"method":  "session/update",
		"params": map[string]any{
			"sessionId": "session-1",
			"update":    map[string]any{"sessionUpdate": kind, "content": map[string]string{"type": "text", "text": text}},
		},
	})
	fmt.Println(string(data))
}

func TestManagerDeclaresMCPServersOnEverySession(t *testing.T) {
	if os.Getenv("PADDOCK_FAKE_ACP") == "1" {
		fakeACP()
		os.Exit(0)
	}
	t.Setenv("PADDOCK_FAKE_ACP", "1")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command, _ := json.Marshal([]string{executable, "-test.run=TestManagerDeclaresMCPServersOnEverySession"})
	t.Setenv("PADDOCK_IMAGE_CLAUDE_COMMAND", string(command))

	manager, err := NewManager(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	server := json.RawMessage(`{"name":"quest","command":"/usr/bin/python3","args":["/app/mail_mcp.py"]}`)
	_, replay, err := manager.Create(ctx, "run", CreateRequest{
		Name: "mcp", Image: "claude", CWD: t.TempDir(), MCPServers: []json.RawMessage{server},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !containsText(replay, "mcp:quest") {
		t.Fatalf("session/new did not receive the MCP server: %s", joinRaw(replay))
	}

	// The instance owns the servers: reconnecting for history has to declare
	// them again, or a replayed conversation comes back without its tools.
	history, temporary, err := manager.Logs(ctx, "mcp")
	if err != nil {
		t.Fatal(err)
	}
	_ = temporary.Stop(ctx)
	if !containsText(history, "mcp:quest") {
		t.Fatalf("session/load did not receive the MCP server: %s", joinRaw(history))
	}

	if _, _, err := manager.Create(ctx, "run", CreateRequest{
		Name: "broken", Image: "claude", CWD: t.TempDir(),
		MCPServers: []json.RawMessage{json.RawMessage(`"quest"`)},
	}); err == nil {
		t.Fatal("a non-object MCP server entry must be rejected")
	}
}

// An agent that will not reopen its own sessions has to say so before a client
// has waited out a reconnect that was never going to work, and the answer has
// to survive the process that produced it: the next attempt is refused without
// spending an adapter on the same question.
func TestManagerRefusesLoadWhenTheImageCannot(t *testing.T) {
	if os.Getenv("PADDOCK_FAKE_ACP") == "1" {
		fakeACP()
		os.Exit(0)
	}
	t.Setenv("PADDOCK_FAKE_ACP", "1")
	t.Setenv("PADDOCK_FAKE_NO_LOAD", "1")
	claude, _ := historyStores(t)
	writeHistory(t, filepath.Join(claude, "projects", "-tmp-one", "session-1.jsonl"), time.Now(),
		`{"type":"user","cwd":"/tmp/one","message":{"role":"user","content":"a previous conversation"}}`,
	)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command, _ := json.Marshal([]string{executable, "-test.run=TestManagerRefusesLoadWhenTheImageCannot"})
	t.Setenv("PADDOCK_IMAGE_CLAUDE_COMMAND", string(command))

	manager, err := NewManager(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	instance, _, err := manager.Create(ctx, "run", CreateRequest{Name: "plain", Image: "claude", CWD: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	if instance.LoadSession {
		t.Fatalf("the image reported no loadSession capability: %#v", instance)
	}
	if supported, known := manager.LoadSupport("claude"); !known || supported {
		t.Fatalf("the capability should be remembered as unsupported: %v %v", supported, known)
	}

	sessions, err := manager.Sessions(ctx, SessionQuery{CWD: "/tmp/one"})
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 1 || sessions[0].LoadSession == nil || *sessions[0].LoadSession {
		t.Fatalf("the listed session should be marked unloadable: %#v", sessions)
	}

	if _, _, err := manager.Create(ctx, "load", CreateRequest{
		Name: "reconnected", Image: "claude", CWD: t.TempDir(), SessionID: "session-1",
	}); err == nil {
		t.Fatal("load must be refused when the image cannot reopen a session")
	}
}

func containsText(events []json.RawMessage, want string) bool {
	return strings.Contains(joinRaw(events), want)
}

func joinRaw(events []json.RawMessage) string {
	parts := make([]string, len(events))
	for i := range events {
		parts[i] = string(events[i])
	}
	return strings.Join(parts, "\n")
}
