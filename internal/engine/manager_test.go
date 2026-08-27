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
	if os.Getenv("ICOOP_FAKE_ACP") == "1" {
		fakeACP()
		os.Exit(0)
	}
	t.Setenv("ICOOP_FAKE_ACP", "1")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command, _ := json.Marshal([]string{executable, "-test.run=TestManagerLifecycle"})
	t.Setenv("ICOOP_IMAGE_CLAUDE_COMMAND", string(command))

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

func fakeACP() {
	scanner := bufio.NewScanner(os.Stdin)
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
			fakeResult(request.ID, map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"loadSession": true}})
		case "session/new":
			fakeResult(request.ID, map[string]any{"sessionId": "session-1"})
		case "session/load":
			fakeUpdate("user_message_chunk", "old question")
			fakeUpdate("agent_message_chunk", "old answer")
			fakeResult(request.ID, map[string]any{})
		case "session/resume":
			fakeResult(request.ID, map[string]any{})
		case "session/prompt":
			var params struct {
				SessionID string `json:"sessionId"`
			}
			_ = json.Unmarshal(request.Params, &params)
			if params.SessionID == "session-1" {
				fakeUpdate("agent_message_chunk", "answer")
			}
			fakeResult(request.ID, map[string]any{"stopReason": "end_turn"})
		default:
			fakeResult(request.ID, map[string]any{})
		}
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
