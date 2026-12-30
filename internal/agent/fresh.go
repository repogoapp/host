package agent

import (
	"context"
	"time"

	"github.com/repogoapp/host/internal/errkind"
)

// ReserveSession records the chosen thread and retry state before dispatch.
// A failed reservation must never send the prompt.
type ReserveSession func(sessionID, turnID string) error

// ErrReserving refuses a turn that would run beside another in its chat.
var ErrReserving = errkind.New(errkind.Unavailable, "a turn or session change is in progress")

type switchRequest struct {
	ctx     context.Context
	reserve ReserveSession
}

func (m *Manager) SendSwitch(ctx context.Context, req TurnRequest, reserve ReserveSession) (TurnStatus, error) {
	if reserve == nil || req.ChatID == "" {
		return TurnStatus{}, ErrInvalidTurn
	}
	if err := ctx.Err(); err != nil {
		return TurnStatus{}, err
	}
	return m.send(req, &switchRequest{ctx: ctx, reserve: reserve})
}

// Delegating asks the live process, never the transcript: work cut short by a
// crash or a restart leaves no ending there.
func (m *Manager) Delegating(kind Kind, sessionID string) bool {
	d, ok := m.adapters[kind].(Delegator)
	return ok && d.Delegating(ChatID(kind, sessionID))
}

// The normal Send reports its id synchronously before dispatch. Return to
// the caller once the turn is registered, without waiting for the reply. One
// that fails before then leaves t as it was: a queued turn is tried again.
func (m *Manager) openTurn(t *turn, asked TurnRequest, adapter Adapter, change *switchRequest) (TurnStatus, error) {
	req := asked.forAdapter()
	if req.SessionID == "" {
		// A fresh turn must never reuse a pooled process under the old alias.
		req.ChatID = t.status.TurnID
	}
	var reply TurnStatus
	ready := make(chan error, 1)
	stop := context.AfterFunc(change.ctx, t.cancel)
	go func() {
		io := m.turnIO(t)
		io.RequireLocal, io.Config = true, req.Config
		io.Session = func(id, model string) error {
			if id == "" || (req.SessionID != "" && req.SessionID != id) {
				return ErrInvalidTurn
			}
			if change == nil {
				m.noteSession(t, id, model)
				return nil
			}
			// Once accepted, the turn outlives the sending connection.
			stop()
			if err := change.ctx.Err(); err != nil {
				return err
			}
			if err := change.reserve(id, t.status.TurnID); err != nil {
				return err
			}
			m.mu.Lock()
			accepted := asked
			accepted.SessionID = id
			m.acceptLocked(t, accepted)
			m.mu.Unlock()
			if _, err := m.enqueue(t, true); err != nil {
				return err
			}
			change = nil // release the source transcripts while the agent runs
			m.begin(t)
			m.noteSession(t, id, model)
			reply = t.snapshot()
			ready <- nil
			return nil
		}
		res, err := adapter.Send(t.ctx, req, io)
		if req.Handoff != nil {
			outcome := "completed"
			if err != nil {
				outcome = "failed"
			}
			if t.ctx.Err() != nil {
				outcome = "cancelled"
			}
			req.Handoff.Observe("turn", outcome)
		}
		if change != nil {
			stop()
			if err == nil {
				err = ErrInvalidTurn
			}
			ready <- err
			return
		}
		m.finish(t, res, err)
	}()
	if err := <-ready; err != nil {
		return TurnStatus{}, err
	}
	return reply, nil
}

// Keep the manager locks out of the database transaction and notifications.
func (m *Manager) claimSession(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if time.Now().Before(m.updateUntil) {
		return ErrUpdating
	}
	if m.reserving[id] || m.running[id] != nil || len(m.pending[id]) != 0 {
		return ErrReserving
	}
	if m.reserving == nil {
		m.reserving = make(map[string]bool)
	}
	m.reserving[id] = true
	return nil
}

func (m *Manager) releaseSession(id string) {
	m.queueMu.Lock()
	defer m.queueMu.Unlock()
	m.mu.Lock()
	delete(m.reserving, id)
	// What was queued meanwhile has no turn ahead of it if this one failed.
	start := m.nextLocked(id)
	m.mu.Unlock()
	start()
}
