package chatlive

import (
	"testing"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/store"
)

// seededTwo is seeded with a second chat, live-2, in the cache.
func seededTwo(t *testing.T) *Manager {
	t.Helper()
	home, db, m, _ := seeded(t, userLine("first"), userLine("second"))
	writeClaudeSession(t, home, "live-2", []string{userLine("other")})
	metas, _ := m.sessions.List()
	for _, meta := range metas {
		events, err := m.sessions.Events(meta)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Sync(meta, events); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

func liveChats(m *Manager, d device.ID) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.subs[d])
}

func mustOpen(t *testing.T, m *Manager, d device.ID, chatID store.ChatID, multi bool) {
	t.Helper()
	if _, err := m.Open(d, chatID, nil, 100, multi); err != nil {
		t.Fatal(err)
	}
}

// A phone switching chats never unsubscribes from the last one: opening the
// next must let it go, watch and room both.
func TestOpeningAnotherChatReplacesTheLast(t *testing.T) {
	m := seededTwo(t)
	defer m.Unsubscribe(phone, "")
	mustOpen(t, m, phone, "claude:live-1", false)
	mustOpen(t, m, phone, "claude:live-2", false)
	if n := liveChats(m, phone); n != 1 {
		t.Errorf("phone holds %d live chats, want 1", n)
	}
	if got := m.emit.Members(chatRoom("claude:live-1")); len(got) != 0 {
		t.Errorf("still in the first chat's room: %v", got)
	}
}

// An app with several windows keeps each chat until it stops that one.
func TestMultiKeepsTheOtherChats(t *testing.T) {
	m := seededTwo(t)
	defer m.Unsubscribe(phone, "")
	mustOpen(t, m, phone, "claude:live-1", true)
	mustOpen(t, m, phone, "claude:live-2", true)
	if n := liveChats(m, phone); n != 2 {
		t.Fatalf("holds %d live chats, want 2", n)
	}
	m.Unsubscribe(phone, "claude:live-1")
	if n := liveChats(m, phone); n != 1 {
		t.Errorf("holds %d live chats after stopping one, want 1", n)
	}
	if got := m.emit.Members(chatRoom("claude:live-2")); len(got) != 1 {
		t.Errorf("the other chat's room has %v, want the device", got)
	}
	mustOpen(t, m, phone, "claude:live-1", true)
	m.Unsubscribe(phone, "")
	if n := liveChats(m, phone); n != 0 {
		t.Errorf("holds %d live chats after stopping all, want 0", n)
	}
}

// A second window on a chat has read further than the first was sent: the
// device's place stays the earlier one, so the first misses nothing.
func TestASecondWindowKeepsTheEarlierPlace(t *testing.T) {
	m := &Manager{
		subs:    map[device.ID]map[store.ChatID]struct{}{phone: {"claude:x": {}}},
		watches: map[store.ChatID]*watch{},
	}
	w := &watch{chatID: "claude:x", nudge: make(chan struct{}, 1), at: map[device.ID]position{phone: {next: 3, generation: 7}}}
	m.watches["claude:x"] = w
	m.attach(phone, "claude:x", true, position{next: 9, generation: 7})
	if got := w.at[phone]; got != (position{next: 3, generation: 7}) {
		t.Errorf("place = %+v, want row 3", got)
	}
	m.attach(phone, "claude:x", false, position{next: 9, generation: 7})
	if got := w.at[phone].next; got != 9 {
		t.Errorf("a phone's resume left it at %d, want 9", got)
	}
}
