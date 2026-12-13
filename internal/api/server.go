package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"gitlab.com/jmbyun/paddock/internal/engine"
)

func Serve(ctx context.Context, listener net.Listener, manager *engine.Manager) error {
	server := &http.Server{Handler: handler(manager), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(shutdownCtx)
	}()
	err := server.Serve(listener)
	if err == http.ErrServerClosed {
		return nil
	}
	return err
}

func handler(manager *engine.Manager) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/_ping", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("OK")) })
	mux.HandleFunc("GET /v1/instances", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, http.StatusOK, manager.List()) })
	mux.HandleFunc("GET /v1/sessions", sessionsHandler(manager))
	mux.HandleFunc("POST /v1/instances", createHandler(manager, "run"))
	mux.HandleFunc("POST /v1/instances/load", createHandler(manager, "load"))
	mux.HandleFunc("POST /v1/instances/resume", createHandler(manager, "resume"))
	mux.HandleFunc("POST /v1/managed-instances", createManagedHandler(manager, "run"))
	mux.HandleFunc("POST /v1/managed-instances/load", createManagedHandler(manager, "load"))
	mux.HandleFunc("POST /v1/instances/{name}/exec", execHandler(manager))
	mux.HandleFunc("GET /v1/instances/{name}/logs", logsHandler(manager))
	mux.HandleFunc("POST /v1/instances/{name}/turns", enqueueTurnHandler(manager))
	mux.HandleFunc("POST /v1/instances/{name}/turns/cancel", cancelTurnHandler(manager))
	mux.HandleFunc("GET /v1/instances/{name}/state", instanceStateHandler(manager))
	mux.HandleFunc("GET /v1/instances/{name}/events", instanceEventsHandler(manager))
	mux.HandleFunc("POST /v1/instances/{name}/config", instanceConfigHandler(manager))
	mux.HandleFunc("POST /v1/instances/{name}/auto-approve", autoApproveHandler(manager))
	mux.HandleFunc("POST /v1/instances/{name}/stop", stopHandler(manager))
	return mux
}

func sessionsHandler(manager *engine.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		limit, _ := strconv.Atoi(query.Get("limit"))
		// image repeats rather than taking a list, so a client that offers only
		// some of the images does not pay for starting an adapter for one it
		// was never going to show.
		sessions, err := manager.Sessions(r.Context(), engine.SessionQuery{Images: query["image"], CWD: query.Get("cwd"), Limit: limit})
		if err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		writeJSON(w, http.StatusOK, sessions)
	}
}

func instanceConfigHandler(manager *engine.Manager) http.HandlerFunc {
	type request struct {
		ConfigID string `json:"configId"`
		Value    any    `json:"value"`
	}
	return func(w http.ResponseWriter, r *http.Request) {
		var body request
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		snapshot, err := manager.SetConfigOption(r.PathValue("name"), body.ConfigID, body.Value)
		if err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		writeJSON(w, http.StatusOK, snapshot)
	}
}

func autoApproveHandler(manager *engine.Manager) http.HandlerFunc {
	type request struct {
		Enabled bool `json:"enabled"`
	}
	return func(w http.ResponseWriter, r *http.Request) {
		var body request
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		snapshot, err := manager.SetAutoApprove(r.PathValue("name"), body.Enabled)
		if err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		writeJSON(w, http.StatusOK, snapshot)
	}
}

func enqueueTurnHandler(manager *engine.Manager) http.HandlerFunc {
	type request struct {
		Params    json.RawMessage `json:"params"`
		Interrupt bool            `json:"interrupt"`
	}
	return func(w http.ResponseWriter, r *http.Request) {
		var body request
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		snapshot, err := manager.Enqueue(r.PathValue("name"), body.Params, body.Interrupt)
		if err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		writeJSON(w, http.StatusAccepted, snapshot)
	}
}

func cancelTurnHandler(manager *engine.Manager) http.HandlerFunc {
	type request struct {
		ClearQueue bool `json:"clearQueue"`
	}
	return func(w http.ResponseWriter, r *http.Request) {
		var body request
		if r.Body != nil {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		if err := manager.CancelTurn(r.PathValue("name"), body.ClearQueue); err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func instanceStateHandler(manager *engine.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		snapshot, err := manager.Snapshot(r.PathValue("name"))
		if err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		writeJSON(w, http.StatusOK, snapshot)
	}
}

func instanceEventsHandler(manager *engine.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		replay, events, unsubscribe, err := manager.Events(r.PathValue("name"), engine.ParseSequence(r.URL.Query().Get("since")))
		if err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		defer unsubscribe()
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		replay = pageEvents(replay, engine.ParseSequence(r.URL.Query().Get("before")), limit)
		w.Header().Set("Content-Type", "application/x-ndjson")
		flusher, _ := w.(http.Flusher)
		// Send the headers now. With nothing to replay the first write would
		// otherwise be the first keepalive, and a client opening the stream
		// before it acts — so as to miss nothing — would sit out five seconds.
		w.WriteHeader(http.StatusOK)
		if flusher != nil {
			flusher.Flush()
		}
		encoder := json.NewEncoder(w)
		for _, event := range replay {
			_ = encoder.Encode(event)
			if flusher != nil {
				flusher.Flush()
			}
		}
		if r.URL.Query().Get("follow") != "true" {
			return
		}
		// A quiet stream has to keep writing something. Every hop between here
		// and the browser is free to sit on a partial buffer until more bytes
		// arrive, which strands the last events of a turn until the agent
		// happens to speak again — the transcript stops mid-conversation and
		// only a reconnect brings back the rest. Clients skip blank lines, so
		// this costs a byte and gives every intermediary a reason to flush.
		keepalive := time.NewTicker(5 * time.Second)
		defer keepalive.Stop()
		for {
			select {
			case event, ok := <-events:
				if !ok {
					return
				}
				_ = encoder.Encode(event)
				if flusher != nil {
					flusher.Flush()
				}
			case <-keepalive.C:
				if _, err := io.WriteString(w, "\n"); err != nil {
					return
				}
				if flusher != nil {
					flusher.Flush()
				}
			case <-r.Context().Done():
				return
			}
		}
	}
}

// pageEvents narrows a replay for a client that does not want the transcript in
// one piece: `before` walks backwards a page at a time and `limit` keeps the
// newest of what is left, so `limit` alone is the tail and the two together are
// the page above whatever the client already holds.
func pageEvents(replay []engine.JournalEvent, before uint64, limit int) []engine.JournalEvent {
	if before > 0 {
		older := make([]engine.JournalEvent, 0, len(replay))
		for _, event := range replay {
			if event.Sequence < before {
				older = append(older, event)
			}
		}
		replay = older
	}
	if limit > 0 && len(replay) > limit {
		replay = replay[len(replay)-limit:]
	}
	return replay
}

func createManagedHandler(manager *engine.Manager, mode string) http.HandlerFunc {
	return createInstanceHandler(manager, mode, true)
}

func createHandler(manager *engine.Manager, mode string) http.HandlerFunc {
	return createInstanceHandler(manager, mode, false)
}

func createInstanceHandler(manager *engine.Manager, mode string, managed bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req engine.CreateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		if managed != (len(req.ManagedCommand) > 0) {
			writeError(w, http.StatusBadRequest, errors.New("managed command requires the managed instance route"))
			return
		}
		instance, replay, err := manager.Create(r.Context(), mode, req)
		if err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		if mode != "load" {
			writeJSON(w, http.StatusCreated, instance)
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusCreated)
		for _, payload := range replay {
			_ = json.NewEncoder(w).Encode(engine.StreamEvent{Instance: instance.Name, Payload: payload})
		}
		payload, _ := json.Marshal(map[string]any{"method": "paddock/instance", "params": instance})
		_ = json.NewEncoder(w).Encode(engine.StreamEvent{Instance: instance.Name, Payload: payload})
	}
}

func execHandler(manager *engine.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var frame map[string]json.RawMessage
		if err := json.NewDecoder(r.Body).Decode(&frame); err != nil {
			writeError(w, http.StatusBadRequest, err)
			return
		}
		events, done, err := manager.Exec(r.Context(), r.PathValue("name"), frame)
		if err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		stream(w, r.PathValue("name"), events, done)
	}
}

func logsHandler(manager *engine.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		replay, temporary, err := manager.Logs(r.Context(), r.PathValue("name"))
		if err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		defer temporary.Stop(context.Background())
		tail := -1
		if value := r.URL.Query().Get("tail"); value != "" {
			tail, _ = strconv.Atoi(value)
		}
		if tail >= 0 && len(replay) > tail {
			replay = replay[len(replay)-tail:]
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		flusher, _ := w.(http.Flusher)
		for _, payload := range replay {
			_ = json.NewEncoder(w).Encode(engine.StreamEvent{Instance: r.PathValue("name"), Payload: payload})
			if flusher != nil {
				flusher.Flush()
			}
		}
		if r.URL.Query().Get("follow") == "true" {
			_ = temporary.Stop(context.Background())
			events, unsubscribe, err := manager.Subscribe(r.PathValue("name"))
			if err != nil {
				return
			}
			defer unsubscribe()
			for payload := range events {
				_ = json.NewEncoder(w).Encode(engine.StreamEvent{Instance: r.PathValue("name"), Payload: payload})
				flusher.Flush()
			}
		}
	}
}

func stopHandler(manager *engine.Manager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		if err := manager.Stop(ctx, r.PathValue("name")); err != nil {
			writeError(w, statusFor(err), err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

func stream(w http.ResponseWriter, name string, events <-chan json.RawMessage, done <-chan error) {
	w.Header().Set("Content-Type", "application/x-ndjson")
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, fmt.Errorf("streaming unsupported"))
		return
	}
	enc := json.NewEncoder(w)
	for {
		select {
		case payload, ok := <-events:
			if ok {
				_ = enc.Encode(engine.StreamEvent{Instance: name, Payload: payload})
				flusher.Flush()
			}
		case err := <-done:
			if err != nil {
				payload, _ := json.Marshal(map[string]any{"method": "paddock/error", "params": map[string]string{"message": err.Error()}})
				_ = enc.Encode(engine.StreamEvent{Instance: name, Payload: payload})
			}
			return
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, err error) {
	writeJSON(w, status, engine.APIError{Message: err.Error(), ACPCode: engine.ACPCode(err)})
}

func statusFor(err error) int {
	message := err.Error()
	if strings.Contains(message, "not found") {
		return http.StatusNotFound
	}
	if strings.Contains(message, "already") {
		return http.StatusConflict
	}
	return http.StatusBadRequest
}
