package engine

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// How many updates the fake agent replays. Comfortably past the 256 a
// subscription channel buffers, which is where this used to stop.
const replayedUpdates = 1500

// Reopening a conversation replays it, and the replay arrives while the call
// that asked for it is still outstanding. Nothing read the subscription until
// that call returned, and its producer drops on a full channel, so everything
// past the buffer was lost — a restored instance came back with the last couple
// of hundred events of a conversation however long it really was.
func TestSessionLoadReplayIsNotCappedByTheSubscriptionBuffer(t *testing.T) {
	if os.Getenv("PADDOCK_FAKE_REPLAY") == "1" {
		fakeReplayACP()
		os.Exit(0)
	}
	t.Setenv("PADDOCK_FAKE_REPLAY", "1")
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	command, _ := json.Marshal([]string{executable, "-test.run=TestSessionLoadReplayIsNotCappedByTheSubscriptionBuffer"})
	t.Setenv("PADDOCK_IMAGE_CLAUDE_COMMAND", string(command))

	manager, err := NewManager(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_, replay, err := manager.Create(ctx, "load", CreateRequest{Name: "t", Image: "claude", CWD: t.TempDir(), SessionID: "session-1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(replay) < replayedUpdates {
		t.Fatalf("the replay came back with %d of %d events", len(replay), replayedUpdates)
	}
	// And every one of them reaches the journal a client pages through.
	held, _, unsubscribe, err := manager.Events("t", 0)
	if err != nil {
		t.Fatal(err)
	}
	unsubscribe()
	if len(held) < replayedUpdates {
		t.Fatalf("the journal holds %d of %d replayed events", len(held), replayedUpdates)
	}
	// In order, and the whole conversation: the first update and the last.
	first, last := textOf(t, held[0].Payload), textOf(t, held[replayedUpdates-1].Payload)
	if first != "update 1" || last != fmt.Sprintf("update %d", replayedUpdates) {
		t.Fatalf("the replay is not the conversation: first %q, last %q", first, last)
	}
}

func textOf(t *testing.T, payload json.RawMessage) string {
	t.Helper()
	var envelope struct {
		Params struct {
			Update struct {
				Content struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"update"`
		} `json:"params"`
	}
	if json.Unmarshal(payload, &envelope) != nil {
		return ""
	}
	return envelope.Params.Update.Content.Text
}

func fakeReplayACP() {
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var request struct {
			ID     int64  `json:"id"`
			Method string `json:"method"`
		}
		if json.Unmarshal(scanner.Bytes(), &request) != nil {
			continue
		}
		switch request.Method {
		case "initialize":
			fakeResult(request.ID, map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"loadSession": true}})
		case "session/load":
			// The whole conversation, as fast as the pipe will take it, which
			// is what a real adapter does and what used to overrun the reader.
			for i := 1; i <= replayedUpdates; i++ {
				fakeUpdate("agent_message_chunk", fmt.Sprintf("update %d", i))
			}
			fakeResult(request.ID, map[string]any{})
		}
	}
}
