package store

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/repogoapp/host/internal/agent"
)

// ChatEvent is something RepoGo did to a chat that its transcript doesn't
// say, kept in state.chat_events and imported among the chat's rows as an
// EventChatEvent whose text is this JSON. Data is Type's own: a ForkEvent.
type ChatEvent struct {
	Type ChatEventType   `json:"type"`
	Data json.RawMessage `json:"data"`
}

// ChatEventType names what happened, and so the shape of ChatEvent.Data.
type ChatEventType string

const ChatEventFork ChatEventType = "fork"

// ForkEvent is a chat's start as a copy of another.
type ForkEvent struct {
	FromChat ChatID `json:"from_chat"`
	// MidReply is whether the original was still replying, so the copy may
	// open on a reply cut short.
	MidReply bool `json:"mid_reply"`
}

// RecordFork is the one writer of state.chat_events: it marks where id was
// forked and copies the events of the chat it came from, whose rows id has.
// Call it before the copy's first import; a copy already imported is read again.
func (s *Store) RecordFork(id ChatID, fork ForkEvent, at time.Time) error {
	kind, sessionID, err := id.parts()
	if err != nil {
		return err
	}
	fromKind, fromSession, err := fork.FromChat.parts()
	if err != nil {
		return err
	}
	data, err := json.Marshal(fork)
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT OR IGNORE INTO state.chat_events (agent, session_id, at, type, data)
		SELECT ?, ?, at, type, data FROM state.chat_events WHERE agent = ? AND session_id = ?`,
		kind, sessionID, fromKind, fromSession); err != nil {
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
