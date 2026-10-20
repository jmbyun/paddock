package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"gitlab.com/jmbyun/paddock/internal/api"
	"gitlab.com/jmbyun/paddock/internal/engine"
)

// The fake agents run as this test binary, selected with -test.run. They are
// no-ops unless PADDOCK_FAKE_AGENT is set, which only the daemon's children see.
func TestFakeAgent(t *testing.T) {
	if os.Getenv("PADDOCK_FAKE_AGENT") == "1" {
		fakeAgent(false)
		os.Exit(0)
	}
}

func TestFakeAgentFailing(t *testing.T) {
	if os.Getenv("PADDOCK_FAKE_AGENT") == "1" {
		fakeAgent(true)
		os.Exit(0)
	}
}

func TestAsk(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test daemon listens on a Unix socket")
	}
	host := startTestDaemon(t)
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	agent := func(test string) string {
		argv, _ := json.Marshal([]string{executable, "-test.run=^" + test + "$"})
		return string(argv)
	}
	t.Setenv("PADDOCK_FAKE_AGENT", "1")
	t.Setenv("PADDOCK_IMAGE", "")
	t.Setenv("PADDOCK_IMAGE_CODEX_COMMAND", agent("TestFakeAgent"))
	t.Setenv("PADDOCK_IMAGE_OPENCODE_COMMAND", agent("TestFakeAgent"))

	t.Run("answers on stdout with the model it was given", func(t *testing.T) {
		out, err := runAsk(t, nil, "--host", host, "--image", "codex", "-m", "Small", "hi")
		if err != nil {
			t.Fatal(err)
		}
		if out != "Hello model=small you said: hi\n" {
			t.Fatalf("unexpected answer %q", out)
		}
	})

	t.Run("flags may follow the prompt", func(t *testing.T) {
		out, err := runAsk(t, nil, "--host", host, "hi", "--image", "codex")
		if err != nil || !strings.Contains(out, "you said: hi") {
			t.Fatalf("answer %q err %v", out, err)
		}
	})

	t.Run("piped stdin is appended to the prompt", func(t *testing.T) {
		out, err := runAsk(t, strings.NewReader("context line\n"), "--host", host, "--image", "codex", "summarise")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "you said: summarise\n\n<stdin>\ncontext line\n</stdin>") {
			t.Fatalf("stdin was not appended: %q", out)
		}
	})

	t.Run("an image that will not start falls through to the next", func(t *testing.T) {
		t.Setenv("PADDOCK_IMAGE_CLAUDE_COMMAND", `["/nonexistent/agent"]`)
		out, err := runAsk(t, nil, "--host", host, "hi")
		if err != nil || !strings.Contains(out, "you said: hi") {
			t.Fatalf("answer %q err %v", out, err)
		}
	})

	t.Run("a turn that fails before answering falls through too", func(t *testing.T) {
		t.Setenv("PADDOCK_IMAGE_CLAUDE_COMMAND", agent("TestFakeAgentFailing"))
		out, err := runAsk(t, nil, "--host", host, "hi")
		if err != nil || out != "Hello model=default you said: hi\n" {
			t.Fatalf("answer %q err %v", out, err)
		}
	})

	t.Run("a named image is never swapped for another", func(t *testing.T) {
		t.Setenv("PADDOCK_IMAGE_CLAUDE_COMMAND", agent("TestFakeAgentFailing"))
		_, err := runAsk(t, nil, "--host", host, "--image", "claude", "hi")
		if exitCode(err) != exitError || !strings.Contains(err.Error(), "Authentication required") {
			t.Fatalf("expected the agent's failure, got %v", err)
		}
	})

	t.Run("permission requests are declined and reported", func(t *testing.T) {
		out, err := runAsk(t, nil, "--host", host, "--image", "codex", "--approve", "deny", "permission")
		if !strings.Contains(out, "chose reject_once") {
			t.Fatalf("permission was not declined: %q", out)
		}
		if exitCode(err) != exitDenied {
			t.Fatalf("expected exit %d, got %v", exitDenied, err)
		}
	})

	t.Run("auto approval lets the daemon answer", func(t *testing.T) {
		out, err := runAsk(t, nil, "--host", host, "--image", "codex", "--approve", "auto", "permission")
		if err != nil || !strings.Contains(out, "chose allow_once") {
			t.Fatalf("answer %q err %v", out, err)
		}
	})

	t.Run("a refusal has its own exit code", func(t *testing.T) {
		_, err := runAsk(t, nil, "--host", host, "--image", "codex", "refuse")
		if exitCode(err) != exitRefused {
			t.Fatalf("expected exit %d, got %v", exitRefused, err)
		}
	})

	t.Run("a timeout cancels the turn", func(t *testing.T) {
		_, err := runAsk(t, nil, "--host", host, "--image", "codex", "--timeout", "500ms", "slow")
		if exitCode(err) != exitTimeout {
			t.Fatalf("expected exit %d, got %v", exitTimeout, err)
		}
	})

	t.Run("nothing is left running", func(t *testing.T) {
		client := api.NewClient(host)
		deadline := time.Now().Add(5 * time.Second)
		for {
			instances, err := client.List(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(instances) == 0 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("instances survived their question: %d", len(instances))
			}
			time.Sleep(20 * time.Millisecond)
		}
	})
}

func startTestDaemon(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "paddock-ask")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	endpoint := "unix://" + filepath.Join(dir, "d.sock")
	listener, err := api.Listen(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := engine.NewManager(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = api.Serve(ctx, listener, manager)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		_ = manager.Close()
	})
	return endpoint
}

// runAsk runs the command with its stdout captured and stdin replaced.
func runAsk(t *testing.T, stdin io.Reader, args ...string) (string, error) {
	t.Helper()
	readOut, writeOut, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	savedOut, savedIn := os.Stdout, os.Stdin
	os.Stdout = writeOut
	if stdin != nil {
		readIn, writeIn, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		go func() {
			_, _ = io.Copy(writeIn, stdin)
			writeIn.Close()
		}()
		os.Stdin = readIn
	} else {
		null, err := os.Open(os.DevNull)
		if err != nil {
			t.Fatal(err)
		}
		defer null.Close()
		os.Stdin = null
	}
	captured := make(chan string)
	go func() {
		data, _ := io.ReadAll(readOut)
		captured <- string(data)
	}()
	runErr := askCommand(args)
	writeOut.Close()
	os.Stdout, os.Stdin = savedOut, savedIn
	return <-captured, runErr
}

func exitCode(err error) int {
	var status *exitStatus
	if errors.As(err, &status) {
		return status.code
	}
	if err != nil {
		return exitError
	}
	return exitOK
}

// fakeAgent speaks just enough ACP for `ask`: one session, a model option,
// and prompts whose text selects the behaviour under test.
func fakeAgent(failing bool) {
	model := "default"
	lines := make(chan []byte)
	go func() {
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			lines <- append([]byte(nil), scanner.Bytes()...)
		}
		close(lines)
	}()
	emit := func(value any) {
		data, _ := json.Marshal(value)
		fmt.Println(string(data))
	}
	result := func(id json.RawMessage, value any) {
		emit(map[string]any{"jsonrpc": "2.0", "id": id, "result": value})
	}
	chunk := func(text string) {
		emit(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{
			"sessionId": "s-1",
			"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]string{"type": "text", "text": text}},
		}})
	}
	var slow json.RawMessage
	for line := range lines {
		var request struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(line, &request) != nil {
			continue
		}
		switch request.Method {
		case "initialize":
			result(request.ID, map[string]any{"protocolVersion": 1, "agentCapabilities": map[string]any{"loadSession": true}})
		case "session/new":
			result(request.ID, map[string]any{"sessionId": "s-1", "configOptions": []map[string]any{{
				"id": "model", "type": "select", "currentValue": "default",
				"options": []map[string]any{{"value": "default", "name": "Default"}, {"value": "small", "name": "Small"}},
			}}})
		case "session/set_config_option":
			var params struct {
				Value string `json:"value"`
			}
			_ = json.Unmarshal(request.Params, &params)
			model = params.Value
			result(request.ID, map[string]any{})
		case "session/cancel":
			if slow != nil {
				result(slow, map[string]any{"stopReason": "cancelled"})
				slow = nil
			}
		case "session/prompt":
			if failing {
				emit(map[string]any{"jsonrpc": "2.0", "id": request.ID, "error": map[string]any{"code": -32000, "message": "Authentication required"}})
				continue
			}
			var params struct {
				Prompt []struct {
					Text string `json:"text"`
				} `json:"prompt"`
			}
			_ = json.Unmarshal(request.Params, &params)
			text := params.Prompt[0].Text
			switch text {
			case "slow":
				slow = request.ID
				chunk("working")
				continue
			case "refuse":
				result(request.ID, map[string]any{"stopReason": "refusal"})
				continue
			case "permission":
				emit(map[string]any{"jsonrpc": "2.0", "id": "perm-1", "method": "session/request_permission", "params": map[string]any{
					"toolCall": map[string]any{"title": "Write a file"},
					"options": []map[string]any{
						{"optionId": "allow_once", "name": "Allow", "kind": "allow_once"},
						{"optionId": "reject_once", "name": "Reject", "kind": "reject_once"},
					},
				}})
				chosen := "nothing"
				for answer := range lines {
					var response struct {
						ID     string `json:"id"`
						Result struct {
							Outcome struct {
								OptionID string `json:"optionId"`
							} `json:"outcome"`
						} `json:"result"`
					}
					if json.Unmarshal(answer, &response) == nil && response.ID == "perm-1" {
						chosen = response.Result.Outcome.OptionID
						break
					}
				}
				chunk("chose " + chosen)
				result(request.ID, map[string]any{"stopReason": "end_turn"})
				continue
			}
			chunk("Hello ")
			chunk("model=" + model + " ")
			chunk("you said: " + text)
			result(request.ID, map[string]any{"stopReason": "end_turn"})
		default:
			result(request.ID, map[string]any{})
		}
	}
}
