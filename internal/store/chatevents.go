package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/session"
)

// ChatEvent is something RepoGo did to a chat that its transcript doesn't
// say, kept in state.chat_events and imported among the chat's rows as an
// EventChatEvent whose text is this JSON. Switches and gaps use the same JSON shape.
type ChatEvent struct {
	Type ChatEventType   `json:"type"`
	Data json.RawMessage `json:"data"`
}

// ChatEventType names what happened, and so the shape of ChatEvent.Data.
type ChatEventType string

const (
	ChatEventFork    ChatEventType = "fork"
	ChatEventSwitch  ChatEventType = "switch_agent"
	ChatEventMissing ChatEventType = "missing_history"
)

// chatEvent is the event m records when the row is RepoGo's own, "" for one
// of an agent's.
func (m Message) chatEvent() (ChatEventType, error) {
	if m.Kind != string(agent.EventChatEvent) {
		return "", nil
	}
	var event ChatEvent
	err := json.Unmarshal([]byte(m.Text), &event)
	return event.Type, err
}

// chatRows is every row of the chat root starts, in order.
func chatRows(r reader, root ChatSession) ([]Message, error) {
	_, sid, err := header(r, root.Session)
	if err != nil {
		return nil, err
	}
	return readEvents(r, eventSelect+` ORDER BY idx`, sid)
}

func rangeMarker(text string) bool {
	var event ChatEvent
	return json.Unmarshal([]byte(text), &event) == nil && (event.Type == ChatEventSwitch || event.Type == ChatEventMissing)
}

// A switch is self-contained because the preceding range may be off the page.
type SwitchEvent struct {
	From SwitchEndpoint `json:"from"`
	To   SwitchEndpoint `json:"to"`
}

type SwitchEndpoint struct {
	Agent      agent.Kind `json:"agent"`
	Model      string     `json:"model"`
	ModelLabel string     `json:"model_label,omitempty"`
}

// ForkEvent is a chat's start as a copy of another.
type ForkEvent struct {
	FromChat ChatID `json:"from_chat"`
	// MidReply is whether the original was still replying, so the copy may
	// open on a reply cut short.
	MidReply bool `json:"mid_reply"`
}

// savedFork is a fork as state.chat_events has it. Settings are what the copy
// starts with, for no agent's file says so: a copied session names an earlier
// turn's, and a waiting fork has none.
type savedFork struct {
	ForkEvent
	Settings session.Settings `json:"settings,omitzero"`
}

// startsWith is the settings a chat was forked with until something is said in
// it, and none after that.
func startsWith(rows []row) session.Settings {
	if len(rows) == 0 || rows[len(rows)-1].kind != string(agent.EventChatEvent) {
		return session.Settings{}
	}
	text, _ := rows[len(rows)-1].text.(string)
	var event ChatEvent
	var fork savedFork
	if json.Unmarshal([]byte(text), &event) != nil || event.Type != ChatEventFork || json.Unmarshal(event.Data, &fork) != nil {
		return session.Settings{}
	}
	return fork.Settings
}

// RecordFork is the one writer of state.chat_events: it marks where id was
// forked, and with what settings, and copies the events before p of the chat
// it came from, whose rows id has.
// Call it before the copy's first import; a copy already imported is read again.
func (s *Store) RecordFork(id ChatID, fork ForkEvent, settings session.Settings, p ForkPoint, at time.Time) error {
	kind, sessionID, err := id.parts()
	if err != nil {
		return err
	}
	fromKind, fromSession, err := fork.FromChat.parts()
	if err != nil {
		return err
	}
	data, err := json.Marshal(savedFork{fork, settings})
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT OR IGNORE INTO state.chat_events (agent, session_id, at, type, data)
		SELECT ?, ?, at, type, data FROM state.chat_events WHERE agent = ? AND session_id = ? ORDER BY at LIMIT ?`,
		kind, sessionID, fromKind, fromSession, p.marks); err != nil {
		return fmt.Errorf("store: copy chat events: %w", err)
	}
	if _, err := tx.Exec(`INSERT INTO state.chat_events (agent, session_id, at, type, data) VALUES (?, ?, ?, ?, ?)`,
		kind, sessionID, at.UnixMilli(), string(ChatEventFork), string(data)); err != nil {
		return fmt.Errorf("store: record fork: %w", err)
	}
	// No file is this size, so the next sweep reads it again.
	if _, err := tx.Exec(`UPDATE sessions SET size_bytes = -1 WHERE agent = ? AND session_id = ?`, kind, sessionID); err != nil {
		return err
	}
	return tx.Commit()
}

const chatEventsQuery = `SELECT at, type, data FROM state.chat_events WHERE agent = ? AND session_id = ? ORDER BY at`

// chatEventRows is one chat's events as rows, oldest first.
func chatEventRows(query *sql.Stmt, kind, sessionID string) ([]row, error) {
	found, err := query.Query(kind, sessionID)
	if err != nil {
		return nil, err
	}
	defer found.Close()
	var out []row
	for found.Next() {
		var at int64
		var kind, data string
		if err := found.Scan(&at, &kind, &data); err != nil {
			return nil, err
		}
		text, err := json.Marshal(ChatEvent{Type: ChatEventType(kind), Data: json.RawMessage(data)})
		if err != nil {
			return nil, err
		}
		out = append(out, row{kind: string(agent.EventChatEvent), text: string(text), at: at})
	}
	return out, found.Err()
}

// withChatEvents puts each event before the first transcript row newer than
// it. The transcript only grows with newer rows, so an event keeps its index.
func withChatEvents(rows, events []row) []row {
	if len(events) == 0 {
		return rows
	}
	out := make([]row, 0, len(rows)+len(events))
	for _, r := range rows {
		at, _ := r.at.(int64)
		for len(events) > 0 && events[0].at.(int64) < at {
			out, events = append(out, events[0]), events[1:]
		}
		out = append(out, r)
	}
	return append(out, events...)
}
