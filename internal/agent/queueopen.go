package agent

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/ids"
)

// openRetry is how soon a queued turn that had to wait is tried again.
const openRetry = 2 * time.Second

type notYet struct{ error }

func (e notYet) Unwrap() error { return e.error }

// NotYet marks a Hooks.Open refusal that passes by itself, such as work the
// old agent still has out: the turn keeps its place and is tried again.
func NotYet(err error) error { return notYet{err} }

func isNotYet(err error) bool {
	var wait notYet
	return errors.As(err, &wait)
}

// Queue adds req to its chat's queue even when nothing runs there, and
// settles which session it continues only once its turn comes.
func (m *Manager) Queue(req TurnRequest) (TurnStatus, error) {
	if _, err := m.checkRequest(&req); err != nil {
		return TurnStatus{}, err
	}
	req.SessionID = ""
	t := m.newTurn(req, ids.New(), time.Now())
	m.queueMu.Lock()
	defer m.queueMu.Unlock()
	m.mu.Lock()
	if time.Now().Before(m.updateUntil) {
		m.mu.Unlock()
		t.cancel()
		return TurnStatus{}, ErrUpdating
	}
	m.turns[t.status.TurnID] = t
	m.pending[req.ChatID] = append(m.pending[req.ChatID], t)
	queue := m.queuedLocked(req.ChatID)
	m.mu.Unlock()
	m.saveQueue(req.ChatID, queue)
	reply := t.snapshot()
	m.next(req.ChatID)
	return reply, nil
}

// straysLocked reports whether t continues a session its chat has left, or
// none: an earlier queued turn, or t itself, changes agents.
func (m *Manager) straysLocked(chatID string, t *turn) bool {
	if m.hooks.Open == nil || m.hooks.HookAlias == nil {
		return false
	}
	if _, _, ok := SplitChatID(chatID); !ok {
		return false
	}
	return t.req.SessionID == "" || m.hooks.HookAlias(ChatID(t.req.Agent, t.req.SessionID)) != chatID
}

// reserveLocked holds t's chat while t's session is settled. t stays in the
// queue, so devices show it and a restart keeps it.
func (m *Manager) reserveLocked(chatID string, t *turn) {
	if m.reserving == nil {
		m.reserving = make(map[string]bool)
	}
	m.reserving[chatID] = true
	t.opening = true
}

// openQueued has the chat settle t's session and start it. One that has to
// wait is tried again, unless now asks for an answer; one that fails holds the
// queue and says why, since the turns behind it follow from it.
func (m *Manager) openQueued(chatID string, t *turn, now bool) error {
	m.mu.Lock()
	ctx, req := t.ctx, t.req
	m.mu.Unlock()
	err := m.hooks.Open(ctx, t.status.TurnID, req)

	m.queueMu.Lock()
	defer m.queueMu.Unlock()
	m.mu.Lock()
	delete(m.reserving, chatID)
	t.opening = false
	if err == nil || !slices.Contains(m.pending[chatID], t) {
		start := m.nextLocked(chatID)
		m.mu.Unlock()
		start()
		return err
	}
	switch {
	case t.held: // by a Stop or a shutdown meanwhile
	case isNotYet(err) && !now:
		if t.retry != nil {
			t.retry.Stop()
		}
		t.retry = time.AfterFunc(openRetry, func() {
			m.queueMu.Lock()
			defer m.queueMu.Unlock()
			m.next(chatID)
		})
		m.mu.Unlock()
		return err
	default:
		m.holdLocked(chatID)
		t.problem = err.Error()
	}
	queue := m.queuedLocked(chatID)
	m.mu.Unlock()
	m.saveQueue(chatID, queue)
	m.log.Warn("a queued turn could not start", "turn", t.status.TurnID, "chat", chatID, "agent", req.Agent, "err", err)
	return err
}

// StartQueued runs a turn Hooks.Open was given on the session its chat is on.
func (m *Manager) StartQueued(turnID string, req TurnRequest) error {
	m.queueMu.Lock()
	defer m.queueMu.Unlock()
	m.mu.Lock()
	t, err := m.openingLocked(turnID, req)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	adapter, ok := m.adapters[req.Agent]
	if !ok {
		m.mu.Unlock()
		return ErrInvalidTurn
	}
	m.acceptLocked(t, req)
	m.running[req.ChatID] = t
	queue := m.dequeueLocked(req.ChatID, t)
	m.mu.Unlock()
	m.saveQueue(req.ChatID, queue)
	go m.execute(t, adapter.Send)
	return nil
}

// SwitchQueued is SendSwitch for a turn Hooks.Open was given.
func (m *Manager) SwitchQueued(ctx context.Context, turnID string, req TurnRequest, reserve ReserveSession) (TurnStatus, error) {
	m.mu.Lock()
	t, err := m.openingLocked(turnID, req)
	adapter := m.adapters[req.Agent]
	m.mu.Unlock()
	if err != nil {
		return TurnStatus{}, err
	}
	if adapter == nil || reserve == nil {
		return TurnStatus{}, ErrInvalidTurn
	}
	if err := adapter.Available(); err != nil {
		return TurnStatus{}, err
	}
	return m.openTurn(t, req, adapter, &switchRequest{ctx: ctx, reserve: func(sessionID, id string) error {
		// Removed, held or edited while the agent opened: nothing switches.
		m.mu.Lock()
		_, err := m.openingLocked(turnID, req)
		m.mu.Unlock()
		if err != nil {
			return err
		}
		return reserve(sessionID, id)
	}})
}

// openingLocked is the queued turn being opened, while req is still what it says.
func (m *Manager) openingLocked(turnID string, req TurnRequest) (*turn, error) {
	t := m.turns[turnID]
	if t == nil || !t.opening || t.held || !slices.Contains(m.pending[req.ChatID], t) {
		return nil, ErrNotQueued
	}
	if time.Now().Before(m.updateUntil) {
		return nil, NotYet(ErrUpdating)
	}
	if t.req.Prompt != req.Prompt {
		return nil, NotYet(errkind.New(errkind.Unavailable, "the message was edited while it was starting"))
	}
	return t, nil
}

// acceptLocked settles t on the agent and session it runs with.
func (m *Manager) acceptLocked(t *turn, req TurnRequest) {
	t.req.Agent, t.req.SessionID, t.req.Config = req.Agent, req.SessionID, req.Config
	t.problem = ""
	t.mu.Lock()
	t.status.Agent, t.status.Model, t.status.Config = req.Agent, req.Config.Model, req.Config
	t.mu.Unlock()
}

// dequeueLocked takes t out of its chat's queue and answers what is left.
func (m *Manager) dequeueLocked(chatID string, t *turn) []StoredTurn {
	if i := slices.Index(m.pending[chatID], t); i >= 0 {
		m.pending[chatID] = slices.Delete(m.pending[chatID], i, i+1)
	}
	return m.queuedLocked(chatID)
}
