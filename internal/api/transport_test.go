package api

import (
	"context"
	"io"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"gitlab.com/jmbyun/paddock/internal/engine"
)

func TestLocalTransportPing(t *testing.T) {
	endpoint := defaultHost()
	if runtime.GOOS != "windows" {
		endpoint = "unix://" + filepath.Join(t.TempDir(), "paddock.sock")
	}
	listener, err := Listen(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	manager, err := engine.NewManager(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, listener, manager) }()

	client := NewClient(endpoint)
	requestCtx, requestCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer requestCancel()
	response, err := client.request(requestCtx, "GET", "/_ping", nil)
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil || string(body) != "OK" {
		t.Fatalf("unexpected ping response %q: %v", body, err)
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	_ = manager.Close()
}
