package engine

import (
	"context"
	"time"
)

// An AutoRemove instance exists to answer one question. The client that asked
// stops it when the answer is in, but cleanup cannot depend on that client: it
// can be killed, lose its terminal, or drop its SSH session at any point, and
// the daemon owns the process either way. These are the daemon's own reasons
// to stop such an instance.
var (
	// autoRemoveUnused is how long an instance may sit without ever having
	// been given a turn. A client creates, configures, then enqueues; one that
	// died in between leaves an agent nobody is going to talk to.
	autoRemoveUnused = 2 * time.Minute
	// autoRemoveStalled is how long an instance may go without a single event
	// while a turn is outstanding. A turn waiting on a permission prompt that
	// its client was going to answer waits forever otherwise.
	autoRemoveStalled = 30 * time.Minute
	// autoRemoveSweep is how often the reaper looks.
	autoRemoveSweep = 30 * time.Second
)

// removeIfFinished stops an AutoRemove instance whose turns have all run, the
// moment the last one ends.
func (m *Manager) removeIfFinished(name string) {
	m.mu.RLock()
	instance := m.instances[name]
	finished := instance != nil && instance.AutoRemove && instance.State == StateRunning &&
		instance.turnsStarted > 0 && m.activeTurns[name] == nil && len(m.queues[name]) == 0
	m.mu.RUnlock()
	if finished {
		m.autoStop(name, "finished")
	}
}

func (m *Manager) reapAutoRemoved() {
	ticker := time.NewTicker(autoRemoveSweep)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
			m.sweepAutoRemoved(time.Now())
		}
	}
}

func (m *Manager) sweepAutoRemoved(now time.Time) {
	type verdict struct{ name, reason string }
	var due []verdict
	m.mu.RLock()
	for name, instance := range m.instances {
		if !instance.AutoRemove || instance.State != StateRunning {
			continue
		}
		busy := m.activeTurns[name] != nil || len(m.queues[name]) != 0
		switch {
		case !busy && instance.turnsStarted > 0:
			due = append(due, verdict{name, "finished"})
		case !busy && now.Sub(instance.CreatedAt) > autoRemoveUnused:
			due = append(due, verdict{name, "unused"})
		case busy && now.Sub(instance.lastActivity) > autoRemoveStalled:
			due = append(due, verdict{name, "stalled"})
		}
	}
	m.mu.RUnlock()
	for _, item := range due {
		m.autoStop(item.name, item.reason)
	}
}

func (m *Manager) autoStop(name, reason string) {
	// Claim it first, so the turn that just ended and a sweep landing in the
	// same moment do not both set out to stop it.
	m.mu.Lock()
	instance := m.instances[name]
	if instance == nil || instance.State != StateRunning {
		m.mu.Unlock()
		return
	}
	instance.State = StateStopping
	m.mu.Unlock()
	m.syntheticEvent(name, "paddock/auto-remove", map[string]any{"reason": reason})
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = m.Stop(ctx, name)
	}()
}
