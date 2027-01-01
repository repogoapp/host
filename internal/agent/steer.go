package agent

import (
	"context"
	"slices"
	"time"

	"github.com/repogoapp/host/internal/ids"
)

// How long an agent may take to accept input into its running turn before
// the input queues instead.
const steerTimeout = 10 * time.Second

// Steer sends req into its chat's running turn when the agent reads input
// mid-turn. It waits in the queue until the agent has read it; steered says
// that it has, and status is then the running turn. Anything else, a refusal
// included, is queued or started as Send does.
func (m *Manager) Steer(req TurnRequest) (status TurnStatus, steered bool, err error) {
	adapter, err := m.checkRequest(&req)
	if err != nil {
		return TurnStatus{}, false, err
	}
	t := m.newTurn(req, ids.New(), time.Now())
	t.steering = true
	status, err = m.submit(t, adapter)
	if err != nil || status.State == StateRunning {
		return status, false, err
	}
	running, err := m.steer(t)
	if err != nil {
		m.log.Info("steer refused; queueing", "chat", req.ChatID, "turn", running.TurnID, "err", err)
	}
	if status = t.snapshot(); status.State != StateDone {
		return status, false, nil
	}
	return running, true, nil
}

// steerQueued sends a waiting turn into the running one, which keeps its own
// mode and permissions: a message queued for others waits for its turn.
func (m *Manager) steerQueued(t *turn) (TurnStatus, error) {
	m.mu.Lock()
	into := m.running[t.snapshot().ChatID]
	if into == nil || !sameLimits(into.req.Config, t.req.Config) {
		m.mu.Unlock()
		return TurnStatus{}, errRunning
	}
	already := t.steering
	t.steering = true
	m.mu.Unlock()
	if already {
		return into.snapshot(), nil
	}
	running, err := m.steer(t)
	if err != nil {
		m.log.Info("send now refused", "chat", running.ChatID, "turn", running.TurnID, "err", err)
		return TurnStatus{}, errRunning
	}
	return running, nil
}

func sameLimits(a, b TurnConfig) bool {
	return (a.Mode == "plan") == (b.Mode == "plan") && a.PermissionMode == b.PermissionMode
}

// steer hands a queued turn, already marked steering, to its chat's running
// one. It keeps its place in the queue until steerRead.
func (m *Manager) steer(t *turn) (running TurnStatus, err error) {
	m.mu.Lock()
	into, req := m.running[t.snapshot().ChatID], t.req
	m.mu.Unlock()
	err = errRunning
	if steerer, ok := m.adapters[req.Agent].(Steerer); ok && into != nil && into.req.Agent == req.Agent {
		running = into.snapshot()
		req.SessionID = into.sessionID()
		ctx, cancel := context.WithTimeout(into.ctx, steerTimeout)
		err = steerer.Steer(ctx, running.TurnID, t.status.TurnID, req.forAdapter())
		cancel()
	}

	m.queueMu.Lock()
	defer m.queueMu.Unlock()
	m.mu.Lock()
	switch {
	case err != nil:
		t.steering = false
	case into.ctx.Err() == nil: // else a Stop meanwhile has held it
		t.held, t.problem = false, ""
	}
	chatID := t.snapshot().ChatID
	waiting, queue := slices.Contains(m.pending[chatID], t), m.queuedLocked(chatID)
	m.mu.Unlock()
	if waiting {
		m.saveQueue(chatID, queue)
	}
	return running, err
}

// steerRead takes a steered turn off its queue: the running turn's agent has
// the message now and answers it there.
func (m *Manager) steerRead(turnID string) {
	m.queueMu.Lock()
	defer m.queueMu.Unlock()
	m.mu.Lock()
	t := m.turns[turnID]
	if t == nil || !t.steering {
		m.mu.Unlock()
		return
	}
	t.steering = false
	chatID := t.snapshot().ChatID
	queue := m.dequeueLocked(chatID, t)
	m.mu.Unlock()
	t.cancel()
	// Not settle: the chat is still working.
	t.end(StateDone, "", nil, "")
	m.forget(t)
	m.saveQueue(chatID, queue)
}

// takeBack gets a steered message back from the agent so it can be edited or
// dropped; ErrNotQueued when the agent keeps it. Any other turn is left alone.
func (m *Manager) takeBack(turnID string) error {
	m.mu.Lock()
	t := m.turns[turnID]
	if t == nil || !t.steering {
		m.mu.Unlock()
		return nil
	}
	kind := t.req.Agent
	into := m.running[t.snapshot().ChatID]
	m.mu.Unlock()
	back := false
	if u, ok := m.adapters[kind].(Unsteerer); ok && into != nil {
		ctx, cancel := context.WithTimeout(into.ctx, steerTimeout)
		back = u.Unsteer(ctx, ChatID(kind, into.sessionID()), turnID)
		cancel()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if back {
		t.steering = false
	}
	if t.steering {
		return ErrNotQueued
	}
	return nil
}

// unreadLocked puts what was steered into a turn that ended before reading it
// first in the queue, waiting like the rest; false when nothing was.
func (m *Manager) unreadLocked(chatID string) bool {
	var unread, rest []*turn
	for _, t := range m.pending[chatID] {
		if t.steering {
			t.steering = false
			unread = append(unread, t)
		} else {
			rest = append(rest, t)
		}
	}
	if len(unread) == 0 {
		return false
	}
	m.pending[chatID] = append(unread, rest...)
	return true
}
