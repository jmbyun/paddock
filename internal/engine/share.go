package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

// Sharing one adapter process among several instances.
//
// An instance is one ACP session. Normally each has an adapter process of its
// own; with PADDOCK_SHARE_IMAGES naming an image (codex is the one this was
// written for), instances of that image whose environments agree, apart from
// the per-bot keys below, open their sessions in one process instead. The API
// does not change: an instance keeps its name, session, journal, queue, and
// pending requests, and stopping it closes its session, the process going
// only with the last of them.
//
// What does change, and is why this is off unless asked for:
//   - The process has one environment. The per-bot keys are taken off it and
//     handed to each session's stdio MCP servers instead, so they reach the
//     tools but not the agent's own shell commands.
//   - Lines the adapter writes to stderr, and notifications naming no
//     session, are journaled for every instance in the process.
//   - When the process dies, every instance in it is left without one.
//   - exec of a method outside session/ is refused: it would reach every
//     session in the process.

// ShareImagesEnv names the images whose instances share a process, comma
// separated. Empty, the default, shares nothing.
const ShareImagesEnv = "PADDOCK_SHARE_IMAGES"

// ShareTempDirEnv, if set, is the TMPDIR (and TMP, TEMP) of a shared process,
// whose instances' own temp directories go to their MCP servers.
const ShareTempDirEnv = "PADDOCK_SHARE_TMPDIR"

// SharedMarkerEnv is set in a shared process's environment, so whoever finds
// it as the parent of a session's tools knows to look at the tools' own
// environment for who they belong to.
const SharedMarkerEnv = "PADDOCK_SHARED_PROCESS"

// perInstanceKeys differ between bots that may still share a process.
var perInstanceKeys = map[string]bool{
	"TMPDIR": true, "TMP": true, "TEMP": true, "GOCACHE": true,
	"CLAUDE_CODE_TMPDIR": true, "IMRS_BASE_BOT": true,
}

type processGroup struct {
	key     string
	process *ACPProcess
	// capabilities answered by initialize, once for the process.
	promptCapabilities map[string]bool
	loadSession        bool
	// mu guards members and sessions. It is taken on the process's reader,
	// so never hold it while waiting on anything; Manager.mu may be held
	// around it, not the other way.
	mu       sync.RWMutex
	members  map[string]bool   // instance name
	sessions map[string]string // session id -> instance name
	fences   chan chan struct{}
}

func shareImages() map[string]bool {
	images := make(map[string]bool)
	for _, name := range strings.Split(os.Getenv(ShareImagesEnv), ",") {
		if name = strings.TrimSpace(name); name != "" {
			images[name] = true
		}
	}
	return images
}

// shareKey is what a shared process is found by: the image and every
// environment variable but the per-instance ones. ok is false when the image
// does not share.
func (m *Manager) shareKey(req CreateRequest) (string, bool) {
	if !m.share[req.Image] {
		return "", false
	}
	keys := make([]string, 0, len(req.Environment))
	for key := range req.Environment {
		if !perInstanceKeys[key] {
			keys = append(keys, key)
		}
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(req.Image)
	for _, arg := range req.ManagedCommand {
		b.WriteString("\x00argv:")
		b.WriteString(arg)
	}
	for _, key := range keys {
		b.WriteString("\x00" + key + "=" + req.Environment[key])
	}
	return b.String(), true
}

// sharedEnvironment is the process's: the request's without the per-instance
// keys, the shared temp directory if one is set, and the marker.
func sharedEnvironment(environment map[string]string) map[string]string {
	shared := map[string]string{SharedMarkerEnv: "1"}
	for key, value := range environment {
		if !perInstanceKeys[key] {
			shared[key] = value
		}
	}
	if dir := strings.TrimSpace(os.Getenv(ShareTempDirEnv)); dir != "" {
		shared["TMPDIR"], shared["TMP"], shared["TEMP"] = dir, dir, dir
	}
	return shared
}

// withInstanceEnvironment adds the request's per-instance keys to each stdio
// MCP server's env, where the server does not set them itself.
func withInstanceEnvironment(servers []json.RawMessage, environment map[string]string) []json.RawMessage {
	var own []string
	for key := range environment {
		if perInstanceKeys[key] {
			own = append(own, key)
		}
	}
	if len(own) == 0 || len(servers) == 0 {
		return servers
	}
	sort.Strings(own)
	out := make([]json.RawMessage, 0, len(servers))
	for _, raw := range servers {
		var server map[string]json.RawMessage
		if json.Unmarshal(raw, &server) != nil || len(server["command"]) == 0 {
			out = append(out, raw) // not stdio: http and sse servers have no env
			continue
		}
		var env []map[string]string
		if len(server["env"]) != 0 && json.Unmarshal(server["env"], &env) != nil {
			out = append(out, raw)
			continue
		}
		set := make(map[string]bool, len(env))
		for _, entry := range env {
			set[entry["name"]] = true
		}
		for _, key := range own {
			if !set[key] {
				env = append(env, map[string]string{"name": key, "value": environment[key]})
			}
		}
		server["env"], _ = json.Marshal(env)
		changed, err := json.Marshal(server)
		if err != nil {
			out = append(out, raw)
			continue
		}
		out = append(out, changed)
	}
	return out
}

// payloadTarget is which instances of g a frame from the process belongs to:
// the one whose session it names, the one whose request it answers, or, for
// a notification naming no session, all of them (nil, true). ok is false for a
// frame that belongs to no instance, such as the answer to a session/new still
// being opened.
func (g *processGroup) payloadTarget(payload json.RawMessage) (name string, ok bool) {
	var envelope struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			SessionID string `json:"sessionId"`
		} `json:"params"`
	}
	if json.Unmarshal(payload, &envelope) != nil {
		return "", true
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if envelope.Params.SessionID != "" {
		name, found := g.sessions[envelope.Params.SessionID]
		return name, found
	}
	if envelope.Method == "" && len(envelope.ID) != 0 {
		var id int64
		if json.Unmarshal(envelope.ID, &id) == nil {
			if owner := g.process.ownerOf(id); owner != "" {
				return owner, g.members[owner]
			}
		}
		return "", false
	}
	return "", true
}

// observeGroup journals what the shared process writes, each frame for the
// instances it belongs to. One observer per process keeps the order the
// agent wrote in, and its fence serves every member.
func (m *Manager) observeGroup(g *processGroup) {
	events, unsubscribe := g.process.Subscribe()
	route := func(payload json.RawMessage) {
		name, ok := g.payloadTarget(payload)
		var targets []string
		if ok && name != "" {
			targets = []string{name}
		} else if ok {
			targets = g.memberNames()
		}
		for _, target := range targets {
			m.recordEvent(target, payload)
		}
	}
	go func() {
		defer unsubscribe()
		for {
			select {
			case payload, ok := <-events:
				if !ok {
					return
				}
				route(payload)
			case fence := <-g.fences:
				for pending := len(events); pending > 0; pending-- {
					payload, ok := <-events
					if !ok {
						break
					}
					route(payload)
				}
				close(fence)
			case <-g.process.done:
				// Its last words first: what it wrote before dying is still
				// in the buffer.
				time.Sleep(50 * time.Millisecond)
				for pending := len(events); pending > 0; pending-- {
					if payload, ok := <-events; ok {
						route(payload)
					}
				}
				m.groupExited(g)
				return
			case <-m.ctx.Done():
				return
			}
		}
	}()
}

// groupExited forgets a process that died, so the next instance starts a new
// one, and tells each instance that was in it. The instances stay listed, as
// an instance whose own process died does.
func (m *Manager) groupExited(g *processGroup) {
	m.mu.Lock()
	if m.groups[g.key] == g {
		delete(m.groups, g.key)
	}
	m.mu.Unlock()
	for _, name := range g.memberNames() {
		m.syntheticEvent(name, "paddock/process", map[string]any{"state": "exited", "shared": true})
	}
}

// subscribeShared is Subscribe for a shared instance: the process's frames
// that belong to name, filtered as they are read so none arrive late.
func (m *Manager) subscribeShared(g *processGroup, name string) (<-chan json.RawMessage, func()) {
	return g.process.SubscribeFiltered(func(payload json.RawMessage) bool {
		target, ok := g.payloadTarget(payload)
		return ok && (target == "" || target == name)
	})
}

func (g *processGroup) memberNames() []string {
	g.mu.RLock()
	defer g.mu.RUnlock()
	names := make([]string, 0, len(g.members))
	for name := range g.members {
		names = append(names, name)
	}
	return names
}

// createShared is Create for an image that shares its process.
func (m *Manager) createShared(ctx context.Context, startCtx context.Context, mode string, req CreateRequest, image Image, key string) (*Instance, []json.RawMessage, error) {
	// One at a time, so two instances arriving together do not each start a
	// process for the same key.
	m.shareMu.Lock()
	defer m.shareMu.Unlock()

	m.mu.Lock()
	g := m.groups[key]
	if g != nil {
		select {
		case <-g.process.done:
			delete(m.groups, key)
			g = nil
		default:
		}
	}
	m.mu.Unlock()
	started := false
	if g == nil {
		process, initializeResponse, err := startInitialized(m.ctx, startCtx, image, req.CWD, sharedEnvironment(req.Environment))
		if err != nil {
			return nil, nil, fmt.Errorf("initialize ACP image: %w", err)
		}
		capabilities := parseInitialize(initializeResponse)
		m.recordLoadSupport(req.Image, capabilities.LoadSession)
		g = &processGroup{key: key, process: process, promptCapabilities: capabilities.PromptCapabilities, loadSession: capabilities.LoadSession,
			members: make(map[string]bool), sessions: make(map[string]string), fences: make(chan chan struct{})}
		started = true
	}
	// A process with no instance left in it is not kept for later.
	abandon := func() {
		if !started {
			return
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = g.process.Stop(stopCtx)
	}
	if mode != "run" && !g.loadSession {
		abandon()
		return nil, nil, errLoadUnsupported(req.Image)
	}
	if mode != "run" {
		g.mu.RLock()
		open := g.sessions[req.SessionID]
		g.mu.RUnlock()
		if open != "" {
			abandon()
			return nil, nil, fmt.Errorf("session %s is already open as instance %q", req.SessionID, open)
		}
	}

	initCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	events, unsubscribe := g.process.Subscribe()
	collected := collectEvents(events)
	method := "session/new"
	servers := withInstanceEnvironment(req.MCPServers, req.Environment)
	params := map[string]any{"cwd": req.CWD, "mcpServers": mcpServersParam(servers)}
	if mode != "run" {
		method = "session/" + mode
		params["sessionId"] = req.SessionID
	}
	response, err := g.process.CallFor(initCtx, req.Name, method, params, nil)
	if err != nil {
		collected()
		unsubscribe()
		abandon()
		return nil, nil, err
	}
	if failure := sessionError(response); failure != nil {
		collected()
		unsubscribe()
		abandon()
		return nil, nil, fmt.Errorf("%s: %w", method, failure)
	}
	sessionID := req.SessionID
	if mode == "run" {
		var envelope struct {
			Result struct {
				SessionID string `json:"sessionId"`
			} `json:"result"`
		}
		if err := json.Unmarshal(response, &envelope); err != nil || envelope.Result.SessionID == "" {
			collected()
			unsubscribe()
			abandon()
			return nil, nil, errors.New("ACP session/new did not return a sessionId")
		}
		sessionID = envelope.Result.SessionID
	}
	all := collected()
	unsubscribe()
	// What the agent sent while opening this session, and nothing of the
	// others' that happened to arrive meanwhile.
	var replay []json.RawMessage
	for _, payload := range all {
		var envelope struct {
			Method string `json:"method"`
			Params struct {
				SessionID string `json:"sessionId"`
			} `json:"params"`
		}
		if json.Unmarshal(payload, &envelope) == nil && envelope.Params.SessionID == sessionID {
			replay = append(replay, payload)
		}
	}
	var sessionEnvelope struct {
		Result struct {
			Modes         json.RawMessage `json:"modes"`
			ConfigOptions json.RawMessage `json:"configOptions"`
		} `json:"result"`
	}
	_ = json.Unmarshal(response, &sessionEnvelope)
	instance := &Instance{Name: req.Name, Image: req.Image, SessionID: sessionID, CWD: req.CWD, State: StateRunning, CreatedAt: time.Now().UTC(), PID: g.process.PID(), Turn: TurnIdle, PromptCapabilities: g.promptCapabilities, LoadSession: g.loadSession, Modes: sessionEnvelope.Result.Modes, ConfigOptions: sessionEnvelope.Result.ConfigOptions, AutoRemove: req.AutoRemove, environment: req.Environment, managedCommand: req.ManagedCommand, mcpServers: req.MCPServers, process: g.process, group: g, lastActivity: time.Now()}
	m.mu.Lock()
	if _, exists := m.instances[req.Name]; exists {
		m.mu.Unlock()
		abandon()
		return nil, nil, fmt.Errorf("instance %q already exists", req.Name)
	}
	m.instances[req.Name] = instance
	g.mu.Lock()
	g.members[req.Name] = true
	g.sessions[sessionID] = req.Name
	g.mu.Unlock()
	m.fences[req.Name] = g.fences
	if started {
		m.groups[key] = g
	}
	err = m.saveLocked()
	m.mu.Unlock()
	if err != nil {
		return nil, nil, err
	}
	if started {
		m.observeGroup(g)
	}
	for _, payload := range replay {
		m.recordEvent(req.Name, payload)
	}
	return cloneInstance(instance), replay, nil
}

// leaveGroup closes a shared instance's session. It reports whether the
// process should go too, because no other instance is left in it.
func (m *Manager) leaveGroup(ctx context.Context, instance *Instance) (last bool) {
	g := instance.group
	m.mu.Lock()
	g.mu.Lock()
	delete(g.members, instance.Name)
	if g.sessions[instance.SessionID] == instance.Name {
		delete(g.sessions, instance.SessionID)
	}
	last = len(g.members) == 0
	g.mu.Unlock()
	if last && m.groups[g.key] == g {
		delete(m.groups, g.key)
	}
	m.mu.Unlock()
	if !last {
		closeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		_, _ = g.process.CallFor(closeCtx, instance.Name, "session/close", map[string]any{"sessionId": instance.SessionID}, nil)
	}
	return last
}

// sharedLogs is Logs for a shared instance. Loading its session in a second
// process is what the adapter codex runs under refuses while the session is
// open in this one, so the history comes from the journal.
func (m *Manager) sharedLogs(name string) []json.RawMessage {
	m.mu.RLock()
	defer m.mu.RUnlock()
	payloads := make([]json.RawMessage, 0, len(m.journal[name]))
	for _, event := range m.journal[name] {
		payloads = append(payloads, event.Payload)
	}
	return payloads
}

// callFor sends a request for an instance: tagged with its name when the
// process is shared, so the answer is journaled for it alone.
func callFor(ctx context.Context, instance *Instance, method string, params any, started chan<- struct{}) (json.RawMessage, error) {
	if instance.group != nil {
		return instance.process.CallFor(ctx, instance.Name, method, params, started)
	}
	return instance.process.CallStarted(ctx, method, params, started)
}
