package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type Manager struct {
	mu               sync.RWMutex
	instances        map[string]*Instance
	turns            map[string]bool
	activeTurns      map[string]*activeTurn
	queues           map[string][]QueuedTurn
	journal          map[string][]JournalEvent
	sequences        map[string]uint64
	pendingRequests  map[string]map[string]json.RawMessage
	eventSubscribers map[string]map[chan JournalEvent]struct{}
	// fences reach each instance's observer; see Manager.fence.
	fences map[string]chan chan struct{}
	// loadSupport remembers what each image answered on initialize. The
	// capability costs an adapter process to learn, so a client deciding
	// whether to offer a session cannot simply ask for it; keeping the last
	// answer lets the session list carry it. It is deliberately not persisted:
	// a new daemon generation has no business asserting what an adapter that
	// may have been upgraded underneath it still supports.
	loadSupport map[string]bool
	// share names the images whose instances share an adapter process, and
	// groups holds those processes by share key (share.go). shareMu makes
	// opening a session in a shared process one at a time.
	share     map[string]bool
	groups    map[string]*processGroup
	shareMu   sync.Mutex
	statePath string
	ctx       context.Context
	cancel    context.CancelFunc
}

type activeTurn struct {
	// Serialize sending a cancel with retiring this turn.
	cancelMu   sync.Mutex
	id         string
	cancelling bool
	started    chan struct{}
}

// journalLimit is how far back a client can page through a conversation. An
// event is a few hundred bytes on average, so this is a handful of megabytes
// per instance and buys back the part of a long conversation that a client
// scrolling upwards was previously told simply did not exist.
const journalLimit = 20000

// journalSlack is how far past the limit the journal may run before it is cut
// back. Trimming copies what it keeps, and doing that the moment the limit is
// reached does it again for every event after — the whole journal, under the
// manager lock, on every message the agent sends. Overshooting spends one copy
// per slack events instead of one per event, which is what makes a limit of
// this size affordable at all.
const journalSlack = 2048

func NewManager(statePath string) (*Manager, error) {
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{instances: make(map[string]*Instance), turns: make(map[string]bool), activeTurns: make(map[string]*activeTurn), queues: make(map[string][]QueuedTurn), journal: make(map[string][]JournalEvent), sequences: make(map[string]uint64), pendingRequests: make(map[string]map[string]json.RawMessage), eventSubscribers: make(map[string]map[chan JournalEvent]struct{}), fences: make(map[string]chan chan struct{}), loadSupport: make(map[string]bool), share: shareImages(), groups: make(map[string]*processGroup), statePath: statePath, ctx: ctx, cancel: cancel}
	if err := m.restorePrevious(); err != nil {
		cancel()
		return nil, err
	}
	go m.reapAutoRemoved()
	return m, nil
}

func (m *Manager) Create(ctx context.Context, mode string, req CreateRequest) (*Instance, []json.RawMessage, error) {
	if err := validateCreate(mode, req); err != nil {
		return nil, nil, err
	}
	m.mu.Lock()
	if _, exists := m.instances[req.Name]; exists {
		m.mu.Unlock()
		return nil, nil, fmt.Errorf("instance %q already exists", req.Name)
	}
	m.mu.Unlock()
	// An image already known to refuse a previous session is refused here,
	// before the adapter process that would only report the same thing after
	// its own startup.
	if supported, known := m.LoadSupport(req.Image); mode != "run" && known && !supported {
		return nil, nil, errLoadUnsupported(req.Image)
	}

	image := Image{Name: req.Image, Managed: true, Command: req.ManagedCommand}
	if len(req.ManagedCommand) == 0 {
		var err error
		image, err = ResolveImage(req.Image)
		if err != nil {
			return nil, nil, err
		}
	}
	if image.Managed && (req.Image == "claude" || req.Image == "codex") {
		req.Environment = maps.Clone(req.Environment)
		if req.Environment == nil {
			req.Environment = make(map[string]string)
		}
		req.Environment["NODE_OPTIONS"] = ""
		req.Environment["NODE_PATH"] = ""
		req.Environment["CODEX_PATH"] = ""
		req.Environment["CLAUDE_CODE_EXECUTABLE"] = ""
	}
	// An update of an npx adapter can take well past the 30 s below, and is
	// what the retry after a broken cache has to wait out.
	startCtx, cancelStart := context.WithTimeout(ctx, 2*time.Minute)
	defer cancelStart()
	if key, ok := m.shareKey(req); ok {
		return m.createShared(ctx, startCtx, mode, req, image, key)
	}
	process, initializeResponse, err := startInitialized(m.ctx, startCtx, image, req.CWD, req.Environment)
	if err != nil {
		return nil, nil, fmt.Errorf("initialize ACP image: %w", err)
	}
	failed := true
	defer func() {
		if failed {
			stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = process.Stop(stopCtx)
		}
	}()

	initCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	capabilities := parseInitialize(initializeResponse)
	promptCapabilities, loadSession := capabilities.PromptCapabilities, capabilities.LoadSession
	m.recordLoadSupport(req.Image, loadSession)
	// session/load and session/resume are the agent's to offer. Refusing them
	// here turns what would otherwise surface as an opaque ACP error, several
	// seconds into a reconnect the caller thought was working, into an answer
	// about the image.
	if mode != "run" && !loadSession {
		return nil, nil, errLoadUnsupported(req.Image)
	}

	events, unsubscribe := process.Subscribe()
	defer unsubscribe()
	collected := collectEvents(events)
	method := "session/new"
	params := map[string]any{"cwd": req.CWD, "mcpServers": mcpServersParam(req.MCPServers)}
	if mode != "run" {
		method = "session/" + mode
		params["sessionId"] = req.SessionID
	}
	response, err := process.Call(initCtx, method, params)
	if err != nil {
		collected()
		return nil, nil, err
	}
	// A refusal comes back as an answer, not as a transport error: Call only
	// fails when the frame never got there. Read plainly, a session/load an
	// agent declined counted as success, and the instance was registered and
	// listed as running with no conversation behind it and no way for anyone to
	// find out why — which is worse than not having it.
	if failure := sessionError(response); failure != nil {
		collected()
		return nil, nil, fmt.Errorf("%s: %w", method, failure)
	}
	sessionID := req.SessionID
	if mode == "run" {
		var envelope struct {
			Result struct {
				SessionID string `json:"sessionId"`
			} `json:"result"`
			Error json.RawMessage `json:"error"`
		}
		if err := json.Unmarshal(response, &envelope); err != nil || envelope.Result.SessionID == "" {
			return nil, nil, errors.New("ACP session/new did not return a sessionId")
		}
		sessionID = envelope.Result.SessionID
	}
	replay := collected()
	var sessionEnvelope struct {
		Result struct {
			Modes         json.RawMessage `json:"modes"`
			ConfigOptions json.RawMessage `json:"configOptions"`
		} `json:"result"`
	}
	_ = json.Unmarshal(response, &sessionEnvelope)
	instance := &Instance{Name: req.Name, Image: req.Image, SessionID: sessionID, CWD: req.CWD, State: StateRunning, CreatedAt: time.Now().UTC(), PID: process.PID(), Turn: TurnIdle, PromptCapabilities: promptCapabilities, LoadSession: loadSession, Modes: sessionEnvelope.Result.Modes, ConfigOptions: sessionEnvelope.Result.ConfigOptions, AutoRemove: req.AutoRemove, environment: req.Environment, managedCommand: req.ManagedCommand, mcpServers: req.MCPServers, process: process, lastActivity: time.Now()}
	m.mu.Lock()
	m.instances[req.Name] = instance
	err = m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		return nil, nil, err
	}
	failed = false
	m.observe(req.Name, process)
	for _, payload := range replay {
		m.recordEvent(req.Name, payload)
	}
	return cloneInstance(instance), replay, nil
}

func (m *Manager) List() []*Instance {
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := make([]*Instance, 0, len(m.instances))
	for _, instance := range m.instances {
		result = append(result, cloneInstance(instance))
	}
	sort.Slice(result, func(i, j int) bool { return result[i].CreatedAt.Before(result[j].CreatedAt) })
	return result
}

func isPrompt(raw json.RawMessage) bool {
	var method string
	return json.Unmarshal(raw, &method) == nil && method == "session/prompt"
}

func (m *Manager) Exec(ctx context.Context, name string, frame map[string]json.RawMessage) (<-chan json.RawMessage, <-chan error, error) {
	m.mu.Lock()
	instance := m.instances[name]
	if instance == nil {
		m.mu.Unlock()
		return nil, nil, fmt.Errorf("instance %q not found", name)
	}
	_, isMethod := frame["method"]
	if isMethod && instance.group != nil {
		var method string
		if json.Unmarshal(frame["method"], &method) != nil || !strings.HasPrefix(method, "session/") {
			m.mu.Unlock()
			return nil, nil, fmt.Errorf("instance %q shares its process: only session/ methods can be sent to it", name)
		}
	}
	if isMethod && (m.turns[name] || (m.activeTurns[name] != nil && isPrompt(frame["method"]))) {
		m.mu.Unlock()
		return nil, nil, fmt.Errorf("instance %q already has an active turn", name)
	}
	if isMethod {
		m.turns[name] = true
	}
	m.mu.Unlock()

	events, unsubscribe := m.subscribeInstance(instance)
	done := make(chan error, 1)
	if !isMethod {
		if err := m.Respond(name, frame); err != nil {
			unsubscribe()
			return nil, nil, err
		}
		done <- nil
		close(done)
		return events, done, nil
	}
	var method string
	if err := json.Unmarshal(frame["method"], &method); err != nil {
		unsubscribe()
		m.clearTurn(name)
		return nil, nil, errors.New("method must be a string")
	}
	var params any = map[string]any{}
	if raw := frame["params"]; len(raw) != 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			unsubscribe()
			m.clearTurn(name)
			return nil, nil, errors.New("params must be JSON")
		}
	}
	if strings.HasPrefix(method, "session/") {
		object, ok := params.(map[string]any)
		if !ok {
			unsubscribe()
			m.clearTurn(name)
			return nil, nil, errors.New("session method params must be an object")
		}
		object["sessionId"] = instance.SessionID
	}
	// Closing the client stream does not stop the adapter's prompt. Keep
	// the reservation until the adapter replies or its process exits.
	callCtx := ctx
	if method == "session/prompt" {
		callCtx = m.ctx
	}
	go func() {
		_, err := callFor(callCtx, instance, method, params, nil)
		unsubscribe()
		m.clearTurn(name)
		done <- err
		close(done)
	}()
	return events, done, nil
}

// sessionError reports what an agent said when it refused to open a session.
// The message is usually the generic one its SDK produces, so the detail beside
// it is the part worth carrying: "no rollout found for thread id …" is an
// answer, where "Internal error" alone is not.
func sessionError(response json.RawMessage) error {
	var envelope struct {
		Error *struct {
			Code    int             `json:"code"`
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data"`
		} `json:"error"`
	}
	if json.Unmarshal(response, &envelope) != nil || envelope.Error == nil {
		return nil
	}
	failure := &ACPError{Code: envelope.Error.Code, Message: envelope.Error.Message}
	var data struct {
		Details string `json:"details"`
	}
	if json.Unmarshal(envelope.Error.Data, &data) == nil {
		failure.Details = data.Details
	}
	return failure
}

// ACPError is the agent's JSON-RPC error answer to a request. Its text is
// the agent's details when it gave some, else its message; Code is kept for
// a client that tells the errors apart by it (ACP's auth_required is -32000).
type ACPError struct {
	Code    int
	Message string
	Details string
}

func (e *ACPError) Error() string {
	switch {
	case e.Details != "":
		return e.Details
	case e.Message != "":
		return e.Message
	}
	return "the agent refused the session"
}

// ACPCode is the agent's JSON-RPC error code somewhere in err, or 0.
func ACPCode(err error) int {
	var failure *ACPError
	if errors.As(err, &failure) {
		return failure.Code
	}
	return 0
}

// agentCapabilities is the part of an initialize response paddock acts on.
type agentCapabilities struct {
	PromptCapabilities map[string]bool
	LoadSession        bool
}

func parseInitialize(response json.RawMessage) agentCapabilities {
	var envelope struct {
		Result struct {
			AgentCapabilities struct {
				PromptCapabilities map[string]bool `json:"promptCapabilities"`
				LoadSession        bool            `json:"loadSession"`
			} `json:"agentCapabilities"`
		} `json:"result"`
	}
	if json.Unmarshal(response, &envelope) != nil {
		return agentCapabilities{PromptCapabilities: map[string]bool{}}
	}
	capabilities := agentCapabilities{
		PromptCapabilities: envelope.Result.AgentCapabilities.PromptCapabilities,
		LoadSession:        envelope.Result.AgentCapabilities.LoadSession,
	}
	if capabilities.PromptCapabilities == nil {
		capabilities.PromptCapabilities = map[string]bool{}
	}
	return capabilities
}

// LoadSupport reports what an image answered on its last initialize, and
// whether it has answered at all in this daemon generation.
func (m *Manager) LoadSupport(image string) (bool, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	supported, known := m.loadSupport[image]
	return supported, known
}

func (m *Manager) recordLoadSupport(image string, supported bool) {
	m.mu.Lock()
	m.loadSupport[image] = supported
	m.mu.Unlock()
}

func errLoadUnsupported(image string) error {
	return fmt.Errorf("image %q cannot reopen a previous session", image)
}

func (m *Manager) clearTurn(name string) {
	m.mu.Lock()
	delete(m.turns, name)
	m.mu.Unlock()
	m.startNext(name)
}

func (m *Manager) Logs(ctx context.Context, name string) ([]json.RawMessage, *ACPProcess, error) {
	m.mu.RLock()
	instance := m.instances[name]
	if instance != nil {
		instance = cloneInstance(instance)
	}
	m.mu.RUnlock()
	if instance == nil {
		return nil, nil, fmt.Errorf("instance %q not found", name)
	}
	if instance.group != nil {
		return m.sharedLogs(name), nil, nil
	}
	image, err := ResolveImage(instance.Image)
	if err != nil {
		return nil, nil, err
	}
	startCtx, cancelStart := context.WithTimeout(ctx, 2*time.Minute)
	defer cancelStart()
	p, _, err := startInitialized(m.ctx, startCtx, image, instance.CWD, instance.environment)
	if err != nil {
		return nil, nil, err
	}
	initCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	events, unsubscribe := p.Subscribe()
	collected := collectEvents(events)
	if _, err := p.Call(initCtx, "session/load", map[string]any{"sessionId": instance.SessionID, "cwd": instance.CWD, "mcpServers": mcpServersParam(instance.mcpServers)}); err != nil {
		collected()
		unsubscribe()
		_ = p.Stop(context.Background())
		return nil, nil, err
	}
	replay := collected()
	unsubscribe()
	return replay, p, nil
}

func (m *Manager) Subscribe(name string) (<-chan json.RawMessage, func(), error) {
	m.mu.RLock()
	instance := m.instances[name]
	m.mu.RUnlock()
	if instance == nil {
		return nil, nil, fmt.Errorf("instance %q not found", name)
	}
	events, unsubscribe := m.subscribeInstance(instance)
	return events, unsubscribe, nil
}

// subscribeInstance follows what an instance's process writes: all of it, or
// for a shared process the part that belongs to this instance.
func (m *Manager) subscribeInstance(instance *Instance) (<-chan json.RawMessage, func()) {
	if instance.group != nil {
		return m.subscribeShared(instance.group, instance.Name)
	}
	return instance.process.Subscribe()
}

func (m *Manager) Stop(ctx context.Context, name string) error {
	m.mu.Lock()
	instance := m.instances[name]
	if instance == nil {
		m.mu.Unlock()
		return fmt.Errorf("instance %q not found", name)
	}
	instance.State = StateStopping
	m.mu.Unlock()
	if instance.group == nil || m.leaveGroup(ctx, instance) {
		if err := instance.process.Stop(ctx); err != nil {
			return err
		}
	}
	m.mu.Lock()
	// End every event stream that was following this instance. Left open, a
	// client waiting for the next event would wait on keepalives forever for an
	// instance that no longer exists.
	for subscriber := range m.eventSubscribers[name] {
		close(subscriber)
	}
	delete(m.eventSubscribers, name)
	delete(m.fences, name)
	delete(m.instances, name)
	delete(m.turns, name)
	delete(m.activeTurns, name)
	delete(m.queues, name)
	delete(m.journal, name)
	delete(m.sequences, name)
	delete(m.pendingRequests, name)
	err := m.saveLocked()
	m.mu.Unlock()
	return err
}

func (m *Manager) Close() error {
	m.cancel()
	m.mu.Lock()
	instances := make([]*Instance, 0, len(m.instances))
	for _, instance := range m.instances {
		instances = append(instances, instance)
	}
	m.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stopped := make(map[*ACPProcess]bool)
	for _, instance := range instances {
		if stopped[instance.process] {
			continue
		}
		stopped[instance.process] = true
		_ = instance.process.Stop(ctx)
	}
	return nil
}

func validateCreate(mode string, req CreateRequest) error {
	if req.Name == "" || req.Image == "" || req.CWD == "" {
		return errors.New("name, image, and cwd are required")
	}
	if !filepath.IsAbs(req.CWD) {
		return errors.New("cwd must be absolute")
	}
	info, err := os.Stat(req.CWD)
	if err != nil || !info.IsDir() {
		return errors.New("cwd must be an existing directory")
	}
	if mode != "run" && req.SessionID == "" {
		return errors.New("sessionId is required")
	}
	if len(req.ManagedCommand) > 0 {
		if err := validateManagedCommand(req.Image, req.ManagedCommand); err != nil {
			return err
		}
	}
	for _, server := range req.MCPServers {
		var object map[string]any
		if json.Unmarshal(server, &object) != nil {
			return errors.New("each mcpServers entry must be a JSON object")
		}
	}
	return nil
}

// mcpServersParam keeps the ACP field present even when there is nothing to
// declare: a nil slice marshals to null, and an agent handed null where it
// expects a list is entitled to refuse the session.
func mcpServersParam(servers []json.RawMessage) []json.RawMessage {
	if len(servers) == 0 {
		return []json.RawMessage{}
	}
	return servers
}

func initializeParams() map[string]any {
	return map[string]any{
		"protocolVersion":    1,
		"clientInfo":         map[string]string{"name": "paddock", "title": "paddock", "version": "0.1.0"},
		"clientCapabilities": map[string]any{"fs": map[string]bool{"readTextFile": false, "writeTextFile": false}, "terminal": false},
	}
}

// collectEvents reads a subscription for as long as it is left running, and
// hands back everything it saw when it is stopped.
//
// It replaces a drain taken after the call that produces the events. A
// subscription channel is buffered and its producer drops on a full one, so
// nothing reading it until the call returns loses every event past the buffer's
// size — which is every replay of a conversation longer than a few hundred
// events. Reading as it arrives has no such ceiling.
func collectEvents(ch <-chan json.RawMessage) func() []json.RawMessage {
	stop := make(chan struct{})
	collected := make(chan []json.RawMessage, 1)
	go func() {
		var held []json.RawMessage
		for {
			select {
			case raw, ok := <-ch:
				if !ok {
					collected <- held
					return
				}
				held = append(held, raw)
			case <-stop:
				// What is still buffered was produced before the stop and
				// belongs to this replay as much as the rest of it.
				for {
					select {
					case raw, ok := <-ch:
						if !ok {
							collected <- held
							return
						}
						held = append(held, raw)
					default:
						collected <- held
						return
					}
				}
			}
		}
	}()
	return func() []json.RawMessage {
		close(stop)
		return <-collected
	}
}

func cloneInstance(instance *Instance) *Instance {
	copy := *instance
	copy.process = instance.process
	return &copy
}

type persistedState struct {
	Instances []persistedInstance `json:"instances"`
}

type persistedInstance struct {
	Name           string            `json:"name"`
	Image          string            `json:"image"`
	SessionID      string            `json:"sessionId"`
	CWD            string            `json:"cwd"`
	PID            int               `json:"pid"`
	Queue          []QueuedTurn      `json:"queue,omitempty"`
	Environment    map[string]string `json:"environment,omitempty"`
	ManagedCommand []string          `json:"managedCommand,omitempty"`
	MCPServers     []json.RawMessage `json:"mcpServers,omitempty"`
	AutoRemove     bool              `json:"autoRemove,omitempty"`
}

func (m *Manager) saveLocked() error {
	state := persistedState{}
	for _, instance := range m.instances {
		state.Instances = append(state.Instances, persistedInstance{Name: instance.Name, Image: instance.Image, SessionID: instance.SessionID, CWD: instance.CWD, PID: instance.PID, Queue: append([]QueuedTurn(nil), m.queues[instance.Name]...), Environment: instance.environment, ManagedCommand: instance.managedCommand, MCPServers: instance.mcpServers, AutoRemove: instance.AutoRemove})
	}
	if err := os.MkdirAll(filepath.Dir(m.statePath), 0o700); err != nil {
		return err
	}
	tmp := m.statePath + ".tmp"
	data, _ := json.MarshalIndent(state, "", "  ")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, m.statePath)
}

func (m *Manager) restorePrevious() error {
	data, err := os.ReadFile(m.statePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var state persistedState
	if err := json.Unmarshal(data, &state); err != nil {
		return err
	}
	for _, instance := range state.Instances {
		_ = reapPID(instance.PID)
	}
	if err := os.Remove(m.statePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	for _, previous := range state.Instances {
		ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		_, _, createErr := m.Create(ctx, "load", CreateRequest{Name: previous.Name, Image: previous.Image, SessionID: previous.SessionID, CWD: previous.CWD, Environment: previous.Environment, ManagedCommand: previous.ManagedCommand, MCPServers: previous.MCPServers, AutoRemove: previous.AutoRemove})
		cancel()
		if createErr != nil {
			continue
		}
		m.mu.Lock()
		m.queues[previous.Name] = append([]QueuedTurn(nil), previous.Queue...)
		if current := m.instances[previous.Name]; current != nil {
			current.QueueDepth = len(previous.Queue)
		}
		_ = m.saveLocked()
		m.mu.Unlock()
		m.startNext(previous.Name)
	}
	return nil
}
