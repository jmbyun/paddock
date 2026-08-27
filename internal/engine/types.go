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
	Name      string        `json:"name"`
	Image     string        `json:"image"`
	SessionID string        `json:"sessionId"`
	CWD       string        `json:"cwd"`
	State     InstanceState `json:"state"`
	CreatedAt time.Time     `json:"createdAt"`
	PID       int           `json:"-"`
	process   *ACPProcess
}

type CreateRequest struct {
	Name        string            `json:"name"`
	Image       string            `json:"image"`
	CWD         string            `json:"cwd"`
	SessionID   string            `json:"sessionId,omitempty"`
	Environment map[string]string `json:"environment,omitempty"`
}

type StreamEvent struct {
	Instance string          `json:"instance"`
	Payload  json.RawMessage `json:"payload"`
}

type APIError struct {
	Message string `json:"message"`
}
