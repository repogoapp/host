package chatlive

import (
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/store"
)

// viewingFor is how long a device's chats.viewing holds unless it says it
// again: a computer that slept or lost its network can't say it stopped.
const viewingFor = 45 * time.Second

// view is the chat a device has in front of its user, and when it last said so.
type view struct {
	chatID store.ChatID
	at     time.Time
}

// Viewing records the chat caller's user is looking at; empty is none.
func (m *Manager) Viewing(caller device.ID, chatID store.ChatID) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if chatID == "" {
		delete(m.viewing, caller)
		return
	}
	m.viewing[caller] = view{chatID, m.now()}
}

// Viewed is whether the user is looking at chatID on some device.
func (m *Manager) Viewed(chatID store.ChatID) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, v := range m.viewing {
		if v.chatID == chatID && m.now().Sub(v.at) < viewingFor {
			return true
		}
	}
	return false
}
