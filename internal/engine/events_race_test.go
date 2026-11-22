package engine

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// A client that stops following as an event goes out: what everyone who
// follows one turn does when it ends, just as the next is announced. The
// channel used to be closed under the send, and the whole daemon went down
// with every bot on it.
func TestUnsubscribingWhileEventsGoOut(t *testing.T) {
	m, err := NewManager(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer m.cancel()
	m.mu.Lock()
	m.instances["bot"] = &Instance{Name: "bot", State: StateRunning}
	m.mu.Unlock()

	failed := make(chan string, 1)
	stop := make(chan struct{})
	var sending sync.WaitGroup
	for range 4 {
		sending.Add(1)
		go func() {
			defer sending.Done()
			defer func() {
				if r := recover(); r != nil {
					select {
					case failed <- fmt.Sprint(r):
					default:
					}
				}
			}()
			payload := json.RawMessage(`{"method":"paddock/turn","params":{"state":"running"}}`)
			for {
				select {
				case <-stop:
					return
				default:
					m.recordEvent("bot", payload)
				}
			}
		}()
	}
	// Enough followers that a send is still under way when one leaves.
	for until := time.Now().Add(2 * time.Second); time.Now().Before(until) && len(failed) == 0; {
		var leave []func()
		for range 50 {
			_, _, unsubscribe, err := m.Events("bot", ^uint64(0))
			if err != nil {
				t.Fatal(err)
			}
			leave = append(leave, unsubscribe)
		}
		for _, unsubscribe := range leave {
			unsubscribe()
		}
	}
	close(stop)
	sending.Wait()
	select {
	case why := <-failed:
		t.Fatalf("recordEvent panicked: %s", why)
	default:
	}
}
