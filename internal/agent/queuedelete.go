package agent

import (
	"slices"

	"github.com/repogoapp/host/internal/errkind"
)

// Why a chat can't be deleted now, as the user reads it.
var (
	ErrWorking  = errkind.New(errkind.Invalid, "the agent is still working in this chat, stop it first")
	ErrStarting = errkind.New(errkind.Invalid, "a queued message is about to start in this chat, remove it first")
)

// DeleteChat runs remove, which deletes the chat, while nothing can start in
// it, then drops its held turns. Only held turns may be waiting: any other is
// about to run. A remove that fails leaves the queue as it was.
func (m *Manager) DeleteChat(chatID string, remove func() error) error {
	if err := m.claimHeld(chatID); err != nil {
		return err
	}
	if err := remove(); err != nil {
		m.releaseSession(chatID)
		return err
	}

	m.queueMu.Lock()
	defer m.queueMu.Unlock()
	m.mu.Lock()
	dropped := m.pending[chatID]
	delete(m.pending, chatID)
	delete(m.reserving, chatID)
	m.mu.Unlock()
	if len(dropped) > 0 {
		m.saveQueue(chatID, nil)
	}
	for _, t := range dropped {
		t.cancel()
		// Not settle: a status would list the deleted chat again.
		t.end(StateStopped, "its chat was deleted", nil, "")
		m.forget(t)
	}
	return nil
}

func (m *Manager) claimHeld(chatID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.running[chatID] != nil {
		return ErrWorking
	}
	if m.reserving[chatID] || slices.ContainsFunc(m.pending[chatID], func(t *turn) bool { return !t.held }) {
		return ErrStarting
	}
	if m.reserving == nil {
		m.reserving = make(map[string]bool)
	}
	m.reserving[chatID] = true
	return nil
}
