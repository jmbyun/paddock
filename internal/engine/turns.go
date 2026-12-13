package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"
)

func (m *Manager) observe(name string, process *ACPProcess) {
	events, unsubscribe := process.Subscribe()
	fences := make(chan chan struct{})
	m.mu.Lock()
	m.fences[name] = fences
	m.mu.Unlock()
	go func() {
		defer unsubscribe()
		for {
			select {
			case payload, ok := <-events:
				if !ok {
					return
				}
				m.recordEvent(name, payload)
			case fence := <-fences:
				// Everything the agent sent before the fence is already in
				// the buffer: the reader delivers in order and never waits.
				// Journal exactly that much, then let the caller go on.
				for pending := len(events); pending > 0; pending-- {
					payload, ok := <-events
					if !ok {
						break
					}
					m.recordEvent(name, payload)
				}
				close(fence)
			case <-m.ctx.Done():
				return
			}
		}
	}()
}

// fence waits until the journal holds everything the agent wrote before now.
//
// The answer to a request reaches its caller directly, while the updates the
// agent wrote ahead of it travel through the observer. Without a fence a turn
// is journaled "completed" ahead of its own last words, and a client that
// stops reading at the end of a turn — or an AutoRemove instance stopped at
// that moment — loses the end of the answer.
func (m *Manager) fence(name string) {
	m.mu.RLock()
	fences := m.fences[name]
	var exited <-chan struct{}
	if instance := m.instances[name]; instance != nil && instance.group != nil {
		exited = instance.process.done
	}
	m.mu.RUnlock()
	if fences == nil {
		return
	}
	done := make(chan struct{})
	select {
	case fences <- done:
	case <-exited:
		// A shared process's observer drains what it left and stops when
		// the process dies: nobody takes the fence.
		return
	case <-time.After(5 * time.Second):
		return
	case <-m.ctx.Done():
		return
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	case <-m.ctx.Done():
	}
}

func (m *Manager) recordEvent(name string, payload json.RawMessage) {
	copyPayload := append(json.RawMessage(nil), payload...)
	m.mu.Lock()
	if m.instances[name] == nil {
		m.mu.Unlock()
		return
	}
	m.sequences[name]++
	event := JournalEvent{Sequence: m.sequences[name], Instance: name, Payload: copyPayload}
	m.journal[name] = append(m.journal[name], event)
	if len(m.journal[name]) > journalLimit+journalSlack {
		m.journal[name] = append([]JournalEvent(nil), m.journal[name][len(m.journal[name])-journalLimit:]...)
	}
	var envelope struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	autoApprove := false
	if json.Unmarshal(copyPayload, &envelope) == nil && envelope.Method != "" && len(envelope.ID) != 0 && string(envelope.ID) != "null" {
		if m.pendingRequests[name] == nil {
			m.pendingRequests[name] = make(map[string]json.RawMessage)
		}
		m.pendingRequests[name][requestID(envelope.ID)] = copyPayload
		autoApprove = envelope.Method == "session/request_permission" && m.instances[name] != nil && m.instances[name].AutoApprove
	}
	if instance := m.instances[name]; instance != nil {
		instance.PendingRequests = len(m.pendingRequests[name])
		instance.lastActivity = time.Now()
		m.applyConfigUpdateLocked(instance, copyPayload)
	}
	// Under the lock, which is what a subscriber's channel is closed under:
	// sending after the unlock met a channel closed meanwhile, and that is a
	// panic. The send never waits.
	for subscriber := range m.eventSubscribers[name] {
		select {
		case subscriber <- event:
		default:
		}
	}
	m.mu.Unlock()
	// After the unlock: Respond takes the lock itself, and emits its own event.
	if autoApprove {
		m.autoApprovePermission(name, copyPayload)
	}
}

// autoApprovePermission answers a session/request_permission on the user's
// behalf. A request whose approval option cannot be identified is left pending
// for a client to answer, so an unrecognised prompt fails closed.
func (m *Manager) autoApprovePermission(name string, payload json.RawMessage) {
	var envelope struct {
		ID     json.RawMessage `json:"id"`
		Params struct {
			Options []struct {
				OptionID string `json:"optionId"`
				Name     string `json:"name"`
				Kind     string `json:"kind"`
			} `json:"options"`
		} `json:"params"`
	}
	if json.Unmarshal(payload, &envelope) != nil {
		return
	}
	optionID := allowOptionID(envelope.Params.Options)
	if optionID == "" {
		m.syntheticEvent(name, "paddock/auto-approve", map[string]any{"state": "skipped", "id": requestID(envelope.ID)})
		return
	}
	result, err := json.Marshal(map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": optionID}})
	if err != nil {
		return
	}
	frame := map[string]json.RawMessage{
		"jsonrpc": json.RawMessage(`"2.0"`),
		"id":      append(json.RawMessage(nil), envelope.ID...),
		"result":  result,
	}
	if err := m.Respond(name, frame); err != nil {
		return
	}
	m.syntheticEvent(name, "paddock/auto-approve", map[string]any{"state": "approved", "id": requestID(envelope.ID), "optionId": optionID})
}

// allowOptionID picks the approval option, or "" when none is identifiable.
// Never falls back to "the first option": that risks selecting a rejection, or
// something destructive, on an agent whose vocabulary we do not recognise.
func allowOptionID(options []struct {
	OptionID string `json:"optionId"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}) string {
	for _, kind := range []string{"allow_once", "allow_always"} {
		for _, option := range options {
			if option.Kind == kind {
				return option.OptionID
			}
		}
	}
	for _, option := range options {
		for _, text := range []string{option.OptionID, option.Name} {
			if allowWording.MatchString(text) && !rejectWording.MatchString(text) {
				return option.OptionID
			}
		}
	}
	return ""
}

var (
	allowWording  = regexp.MustCompile(`(?i)^\s*(allow|accept|approve|yes|proceed|continue)`)
	rejectWording = regexp.MustCompile(`(?i)(reject|deny|cancel|abort|refuse|never)`)
)

// SetAutoApprove toggles unattended approval for one instance. Enabling it also
// clears whatever is already waiting, otherwise the prompt on screen would
// still need a manual answer before the setting appeared to take effect.
func (m *Manager) SetAutoApprove(name string, enabled bool) (*InstanceSnapshot, error) {
	m.mu.Lock()
	instance := m.instances[name]
	if instance == nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("instance %q not found", name)
	}
	instance.AutoApprove = enabled
	pending := make([]json.RawMessage, 0, len(m.pendingRequests[name]))
	if enabled {
		for _, payload := range m.pendingRequests[name] {
			pending = append(pending, append(json.RawMessage(nil), payload...))
		}
	}
	m.mu.Unlock()
	m.syntheticEvent(name, "paddock/auto-approve", map[string]any{"state": "setting", "enabled": enabled})
	for _, payload := range pending {
		m.autoApprovePermission(name, payload)
	}
	return m.Snapshot(name)
}

func (m *Manager) applyConfigUpdateLocked(instance *Instance, payload json.RawMessage) {
	var envelope struct {
		Method string `json:"method"`
		Params struct {
			Update struct {
				SessionUpdate string          `json:"sessionUpdate"`
				ConfigOptions json.RawMessage `json:"configOptions"`
				CurrentModeID string          `json:"currentModeId"`
			} `json:"update"`
		} `json:"params"`
	}
	if json.Unmarshal(payload, &envelope) != nil || envelope.Method != "session/update" {
		return
	}
	switch envelope.Params.Update.SessionUpdate {
	case "config_option_update":
		if len(envelope.Params.Update.ConfigOptions) != 0 {
			instance.ConfigOptions = append(json.RawMessage(nil), envelope.Params.Update.ConfigOptions...)
		}
	case "current_mode_update":
		if envelope.Params.Update.CurrentModeID == "" {
			return
		}
		var modes map[string]any
		if json.Unmarshal(instance.Modes, &modes) != nil {
			modes = map[string]any{}
		}
		modes["currentModeId"] = envelope.Params.Update.CurrentModeID
		instance.Modes, _ = json.Marshal(modes)
	}
}

func (m *Manager) syntheticEvent(name, method string, params any) {
	payload, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	m.recordEvent(name, payload)
}

func (m *Manager) Enqueue(name string, params json.RawMessage, interrupt bool) (*InstanceSnapshot, error) {
	if len(params) == 0 || string(params) == "null" {
		return nil, errors.New("params are required")
	}
	var object map[string]any
	if json.Unmarshal(params, &object) != nil {
		return nil, errors.New("params must be a JSON object")
	}
	turn := QueuedTurn{ID: fmt.Sprintf("turn-%d", time.Now().UnixNano()), Params: append(json.RawMessage(nil), params...), CreatedAt: time.Now().UTC()}
	m.mu.Lock()
	instance := m.instances[name]
	if instance == nil {
		m.mu.Unlock()
		return nil, fmt.Errorf("instance %q not found", name)
	}
	active := m.activeTurns[name]
	if interrupt && active != nil {
		m.queues[name] = append([]QueuedTurn{turn}, m.queues[name]...)
	} else {
		m.queues[name] = append(m.queues[name], turn)
	}
	instance.QueueDepth = len(m.queues[name])
	_ = m.saveLocked()
	shouldStart := active == nil
	m.mu.Unlock()
	// Carry the prompt itself: agents are not required to echo a new turn back
	// as a user_message_chunk (Codex does not), so without this the journal has
	// no record of what the user asked and a reloading client loses the message.
	m.syntheticEvent(name, "paddock/queue", map[string]any{"action": "enqueued", "turnId": turn.ID, "params": turn.Params})
	if shouldStart {
		m.startNext(name)
	} else if interrupt {
		if err := m.CancelTurn(name, false); err != nil {
			return nil, err
		}
	}
	return m.Snapshot(name)
}

func (m *Manager) startNext(name string) {
	m.mu.Lock()
	instance := m.instances[name]
	if instance == nil || m.activeTurns[name] != nil || m.turns[name] || len(m.queues[name]) == 0 {
		m.mu.Unlock()
		return
	}
	turn := m.queues[name][0]
	m.queues[name] = m.queues[name][1:]
	started := make(chan struct{})
	active := &activeTurn{id: turn.ID, started: started}
	m.activeTurns[name] = active
	instance.Turn = TurnRunning
	instance.turnsStarted++
	instance.QueueDepth = len(m.queues[name])
	_ = m.saveLocked()
	owner := instance
	sessionID := instance.SessionID
	m.mu.Unlock()

	go func() {
		m.syntheticEvent(name, "paddock/turn", map[string]any{"state": "running", "turnId": turn.ID})
		var params map[string]any
		_ = json.Unmarshal(turn.Params, &params)
		params["sessionId"] = sessionID
		response, err := callFor(m.ctx, owner, "session/prompt", params, started)
		m.fence(name)
		state := "completed"
		message := ""
		stopReason := ""
		code := 0
		if err != nil {
			state, message = "failed", err.Error()
		} else if failure := sessionError(response); failure != nil {
			// The agent answered the prompt with an error rather than a stop
			// reason: an expired login, a quota, a model it will not serve.
			// That is a turn that did not happen, and a client deciding
			// whether to try another image needs to be able to tell.
			state, message, code = "failed", failure.Error(), ACPCode(failure)
		} else {
			stopReason = promptStopReason(response)
		}
		active.cancelMu.Lock()
		m.mu.Lock()
		if m.activeTurns[name] == active {
			delete(m.activeTurns, name)
			if currentInstance := m.instances[name]; currentInstance != nil {
				currentInstance.Turn = TurnIdle
			}
		}
		_ = m.saveLocked()
		m.mu.Unlock()
		active.cancelMu.Unlock()
		ended := map[string]any{"state": state, "turnId": turn.ID, "message": message}
		if code != 0 {
			// The agent's JSON-RPC code: -32000 is ACP's auth_required.
			ended["code"] = code
		}
		if stopReason != "" {
			ended["stopReason"] = stopReason
		}
		m.syntheticEvent(name, "paddock/turn", ended)
		m.startNext(name)
		m.removeIfFinished(name)
	}()
}

// promptStopReason reads why a session/prompt ended: end_turn, cancelled,
// refusal, max_tokens, max_turn_requests. Carried on the turn event so a client
// that only follows the journal learns it without a second request.
func promptStopReason(response json.RawMessage) string {
	var envelope struct {
		Result struct {
			StopReason string `json:"stopReason"`
		} `json:"result"`
	}
	if json.Unmarshal(response, &envelope) != nil {
		return ""
	}
	return envelope.Result.StopReason
}

func (m *Manager) CancelTurn(name string, clearQueue bool) error {
	m.mu.Lock()
	instance := m.instances[name]
	if instance == nil {
		m.mu.Unlock()
		return fmt.Errorf("instance %q not found", name)
	}
	active := m.activeTurns[name]
	if clearQueue {
		m.queues[name] = nil
		instance.QueueDepth = 0
	}
	sendCancel := active != nil && !active.cancelling
	if sendCancel {
		active.cancelling = true
		instance.Turn = TurnCancelling
	}
	_ = m.saveLocked()
	process := instance.process
	sessionID := instance.SessionID
	if !sendCancel {
		m.mu.Unlock()
		return nil
	}
	started := active.started
	m.mu.Unlock()
	select {
	case <-started:
	case <-m.ctx.Done():
		return m.ctx.Err()
	}
	active.cancelMu.Lock()
	defer active.cancelMu.Unlock()
	m.mu.RLock()
	stillActive := m.activeTurns[name] == active
	m.mu.RUnlock()
	if !stillActive {
		return nil
	}
	m.syntheticEvent(name, "paddock/turn", map[string]any{"state": "cancelling", "turnId": active.id})
	return process.Write(map[string]any{"jsonrpc": "2.0", "method": "session/cancel", "params": map[string]any{"sessionId": sessionID}})
}

func (m *Manager) Respond(name string, frame map[string]json.RawMessage) error {
	if len(frame["jsonrpc"]) == 0 {
		// The ACP SDK rejects a pending request whose response fails its
		// isResponseMessage guard, and that guard requires jsonrpc == "2.0".
		// A client omitting it looks to the agent like a denied permission, so
		// fill it in rather than passing the frame through verbatim.
		complete := make(map[string]json.RawMessage, len(frame)+1)
		for key, value := range frame {
			complete[key] = value
		}
		complete["jsonrpc"] = json.RawMessage(`"2.0"`)
		frame = complete
	}
	id := requestID(frame["id"])
	// Claim the request before writing it. Every client watching an instance is
	// shown the same permission prompt, so two of them can answer within the
	// same breath; unclaimed, both frames reach the agent and whichever of
	// "allow" and "reject" landed second decides it, with nothing on either
	// screen saying so.
	m.mu.Lock()
	instance := m.instances[name]
	if instance == nil {
		m.mu.Unlock()
		return fmt.Errorf("instance %q not found", name)
	}
	claimed, pending := m.pendingRequests[name][id]
	if !pending {
		m.mu.Unlock()
		// Already answered, by another client or by auto-approve. The loser of
		// that race did nothing wrong, so this is a no-op rather than an error.
		return nil
	}
	delete(m.pendingRequests[name], id)
	instance.PendingRequests = len(m.pendingRequests[name])
	_ = m.saveLocked()
	m.mu.Unlock()
	if err := instance.process.Write(frame); err != nil {
		// The agent never saw the answer, so the prompt is still outstanding:
		// put it back rather than stranding it off every client's screen.
		m.mu.Lock()
		if m.pendingRequests[name] != nil {
			m.pendingRequests[name][id] = claimed
			if current := m.instances[name]; current != nil {
				current.PendingRequests = len(m.pendingRequests[name])
			}
			_ = m.saveLocked()
		}
		m.mu.Unlock()
		return err
	}
	m.syntheticEvent(name, "paddock/request", map[string]any{"state": "answered", "id": id})
	return nil
}

func (m *Manager) SetConfigOption(name, configID string, value any) (*InstanceSnapshot, error) {
	if configID == "" {
		return nil, errors.New("configId is required")
	}
	m.mu.RLock()
	instance := m.instances[name]
	if instance == nil {
		m.mu.RUnlock()
		return nil, fmt.Errorf("instance %q not found", name)
	}
	owner, sessionID := instance, instance.SessionID
	hasConfigOptions := len(instance.ConfigOptions) != 0 && string(instance.ConfigOptions) != "null" && string(instance.ConfigOptions) != "[]"
	m.mu.RUnlock()
	method := "session/set_config_option"
	params := map[string]any{"sessionId": sessionID, "configId": configID, "value": value}
	if !hasConfigOptions && configID == "mode" {
		method = "session/set_mode"
		params = map[string]any{"sessionId": sessionID, "modeId": value}
	}
	ctx, cancel := context.WithTimeout(m.ctx, 30*time.Second)
	defer cancel()
	if _, err := callFor(ctx, owner, method, params, nil); err != nil {
		return nil, err
	}
	m.mu.Lock()
	if current := m.instances[name]; current != nil {
		var options []map[string]any
		if json.Unmarshal(current.ConfigOptions, &options) == nil {
			for _, option := range options {
				if option["id"] == configID {
					option["currentValue"] = value
				}
			}
			current.ConfigOptions, _ = json.Marshal(options)
		}
		if configID == "mode" {
			var modes map[string]any
			if json.Unmarshal(current.Modes, &modes) == nil {
				modes["currentModeId"] = value
				current.Modes, _ = json.Marshal(modes)
			}
		}
		_ = m.saveLocked()
	}
	m.mu.Unlock()
	m.syntheticEvent(name, "paddock/config", map[string]any{"configId": configID, "value": value})
	return m.Snapshot(name)
}

func requestID(raw json.RawMessage) string {
	var value any
	if json.Unmarshal(raw, &value) == nil {
		return fmt.Sprint(value)
	}
	return string(raw)
}

func (m *Manager) Snapshot(name string) (*InstanceSnapshot, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	instance := m.instances[name]
	if instance == nil {
		return nil, fmt.Errorf("instance %q not found", name)
	}
	snapshot := &InstanceSnapshot{Name: name, Turn: instance.Turn, Queue: append([]QueuedTurn{}, m.queues[name]...), PendingRequests: []PendingRequest{}, LastSequence: m.sequences[name], PromptCapabilities: instance.PromptCapabilities, Modes: append(json.RawMessage(nil), instance.Modes...), ConfigOptions: append(json.RawMessage(nil), instance.ConfigOptions...), AutoApprove: instance.AutoApprove}
	if active := m.activeTurns[name]; active != nil {
		snapshot.ActiveTurnID = active.id
	}
	for id, payload := range m.pendingRequests[name] {
		snapshot.PendingRequests = append(snapshot.PendingRequests, PendingRequest{ID: id, Payload: append(json.RawMessage(nil), payload...)})
	}
	return snapshot, nil
}

func (m *Manager) Events(name string, since uint64) ([]JournalEvent, <-chan JournalEvent, func(), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.instances[name] == nil {
		return nil, nil, nil, fmt.Errorf("instance %q not found", name)
	}
	replay := make([]JournalEvent, 0)
	for _, event := range m.journal[name] {
		if event.Sequence > since {
			replay = append(replay, event)
		}
	}
	channel := make(chan JournalEvent, 256)
	if m.eventSubscribers[name] == nil {
		m.eventSubscribers[name] = make(map[chan JournalEvent]struct{})
	}
	m.eventSubscribers[name][channel] = struct{}{}
	unsubscribe := func() {
		m.mu.Lock()
		if _, ok := m.eventSubscribers[name][channel]; ok {
			delete(m.eventSubscribers[name], channel)
			close(channel)
		}
		m.mu.Unlock()
	}
	return replay, channel, unsubscribe, nil
}

func ParseSequence(value string) uint64 {
	sequence, _ := strconv.ParseUint(value, 10, 64)
	return sequence
}

func (m *Manager) waitForIdle(ctx context.Context, name string) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		m.mu.RLock()
		idle := m.activeTurns[name] == nil && len(m.queues[name]) == 0
		m.mu.RUnlock()
		if idle {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
