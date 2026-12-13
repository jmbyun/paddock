package engine

import (
	"encoding/json"
	"time"
)

type processTree interface {
	Stop(grace time.Duration) error
}

type InstanceState string

const (
	StateStarting InstanceState = "starting"
	StateRunning  InstanceState = "running"
	StateStopping InstanceState = "stopping"
)

type Instance struct {
	Name               string          `json:"name"`
	Image              string          `json:"image"`
	SessionID          string          `json:"sessionId"`
	CWD                string          `json:"cwd"`
	State              InstanceState   `json:"state"`
	CreatedAt          time.Time       `json:"createdAt"`
	PID                int             `json:"-"`
	Turn               TurnState       `json:"turn"`
	QueueDepth         int             `json:"queueDepth"`
	PendingRequests    int             `json:"pendingRequests"`
	PromptCapabilities map[string]bool `json:"promptCapabilities,omitempty"`
	// LoadSession is whether the image will reopen one of its own sessions.
	// An instance that cannot be reconnected is still perfectly usable; it
	// simply ends for good when it stops.
	LoadSession   bool            `json:"loadSession"`
	Modes         json.RawMessage `json:"modes,omitempty"`
	ConfigOptions json.RawMessage `json:"configOptions,omitempty"`
	// AutoApprove answers permission requests without a client in the loop.
	// Deliberately absent from persistedInstance: it resets on daemon restart.
	AutoApprove bool `json:"autoApprove"`
	// AutoRemove marks an instance created for one question: the daemon stops
	// it once its turns have run out, and reaps it if nobody ever asks or the
	// client that was going to answer it went away mid-turn.
	AutoRemove     bool `json:"autoRemove"`
	environment    map[string]string
	managedCommand []string
	// turnsStarted and lastActivity are what the reaper judges an AutoRemove
	// instance by. Neither is worth persisting: a restored instance starts its
	// grace period again.
	turnsStarted int
	lastActivity time.Time
	// mcpServers belongs to the instance, not to one session opening: `logs`
	// and post-restart reconnects have to hand the agent the same servers, or
	// a replayed conversation loses the tools it was held with.
	mcpServers []json.RawMessage
	process    *ACPProcess
	// group is the shared process this instance is a session in, or nil when
	// process is its own (share.go).
	group *processGroup
}

type TurnState string

const (
	TurnIdle       TurnState = "idle"
	TurnRunning    TurnState = "running"
	TurnCancelling TurnState = "cancelling"
)

type QueuedTurn struct {
	ID        string          `json:"id"`
	Params    json.RawMessage `json:"params"`
	CreatedAt time.Time       `json:"createdAt"`
}

type PendingRequest struct {
	ID      string          `json:"id"`
	Payload json.RawMessage `json:"payload"`
}

type InstanceSnapshot struct {
	Name               string           `json:"name"`
	Turn               TurnState        `json:"turn"`
	ActiveTurnID       string           `json:"activeTurnId,omitempty"`
	Queue              []QueuedTurn     `json:"queue"`
	PendingRequests    []PendingRequest `json:"pendingRequests"`
	LastSequence       uint64           `json:"lastSequence"`
	PromptCapabilities map[string]bool  `json:"promptCapabilities"`
	Modes              json.RawMessage  `json:"modes,omitempty"`
	ConfigOptions      json.RawMessage  `json:"configOptions,omitempty"`
	AutoApprove        bool             `json:"autoApprove"`
}

type JournalEvent struct {
	Sequence uint64          `json:"sequence"`
	Instance string          `json:"instance"`
	Payload  json.RawMessage `json:"payload"`
}

type CreateRequest struct {
	Name           string            `json:"name"`
	Image          string            `json:"image"`
	CWD            string            `json:"cwd"`
	SessionID      string            `json:"sessionId,omitempty"`
	Environment    map[string]string `json:"environment,omitempty"`
	ManagedCommand []string          `json:"managedCommand,omitempty"`
	// MCPServers are ACP MCP server definitions, kept in their provider-defined
	// shape and passed through to session/new, session/load, and session/resume.
	MCPServers []json.RawMessage `json:"mcpServers,omitempty"`
	// AutoRemove stops the instance after its last queued turn finishes. See
	// Instance.AutoRemove.
	AutoRemove bool `json:"autoRemove,omitempty"`
}

type StreamEvent struct {
	Instance string          `json:"instance"`
	Payload  json.RawMessage `json:"payload"`
}

type APIError struct {
	Message string `json:"message"`
	// ACPCode is the agent's JSON-RPC error code when the agent refused the
	// request (ACP's auth_required is -32000).
	ACPCode int `json:"acpCode,omitempty"`
}
