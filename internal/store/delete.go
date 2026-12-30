package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// Delete drops one chat: its events, its subagents, its search row, its row,
// and the user's marks and handle.
// The provider file is already gone by the time this is called.
func (s *Store) Delete(id ChatID) error {
	kind, sessionID, err := id.parts()
	if err != nil {
		return err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`DELETE FROM events WHERE sid IN (SELECT sid FROM sessions WHERE agent = ? AND session_id = ?)`, kind, sessionID); err != nil {
		return err
	}
	if err := dropSubagents(tx, kind, sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec(deleteSearchRow, kind, sessionID); err != nil {
		return err
	}
	res, err := tx.Exec(`DELETE FROM sessions WHERE agent = ? AND session_id = ?`, kind, sessionID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("%w: chat %q", ErrNotFound, id)
	}
	if err := s.markDeleted(tx, kind, sessionID); err != nil {
		return err
	}
	freed, err := s.dropChatState(tx, kind, sessionID)
	if err != nil {
		return err
	}
	if err := s.keepRevFloor(tx); err != nil {
		return err
	}
	if err := s.commitChatDelete(tx, kind, sessionID); err != nil {
		return err
	}
	s.dropFork(id)
	s.notify(Change{Changed: freed, Removed: []ChatID{id}})
	return nil
}

// dropUnstarted removes a fork its picked agent never took over.
func (s *Store) dropUnstarted(id ChatID) error {
	err := s.Delete(id)
	if !errors.Is(err, ErrNotFound) {
		return err
	}
	// A rebuilt cache has no row for it.
	if _, err := s.db.Exec(`DELETE FROM state.chat_events WHERE agent = ? AND session_id = ?`, id.Kind(), id.SessionID()); err != nil {
		return err
	}
	if err := s.forgetRoot(id); err != nil {
		return err
	}
	s.dropFork(id)
	return nil
}

// Prune deletes every synced session whose key is not in keep, a complete
// listing, and reports how many went. Rows SetStatus inserted before their
// transcript exists were never synced, so they stay.
func (s *Store) Prune(keep map[string]bool) (int, error) {
	synced, err := selectChats(s.db, `SELECT agent, session_id FROM sessions WHERE synced_at > 0`)
	if err != nil {
		return 0, err
	}
	var stale []ChatID
	for _, id := range synced {
		if kind, sessionID, _ := id.split(); !keep[key(kind, sessionID)] {
			stale = append(stale, id)
		}
	}
	if len(stale) == 0 {
		return 0, nil
	}

	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var freed []ChatID
	var removed []ChatID
	for _, id := range stale {
		// Its history is also in RepoGo's own files.
		if _, forked := s.forkedChat(id); forked || s.JoinedSource(id) {
			continue
		}
		removed = append(removed, id)
		kind, sessionID, _ := id.split()
		if _, err := tx.Exec(`DELETE FROM events WHERE sid IN (SELECT sid FROM sessions WHERE agent = ? AND session_id = ?)`, kind, sessionID); err != nil {
			return 0, err
		}
		if err := dropSubagents(tx, kind, sessionID); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(deleteSearchRow, kind, sessionID); err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`DELETE FROM sessions WHERE agent = ? AND session_id = ?`, kind, sessionID); err != nil {
			return 0, err
		}
		if err := s.markDeleted(tx, kind, sessionID); err != nil {
			return 0, err
		}
		children, err := s.dropChatState(tx, kind, sessionID)
		if err != nil {
			return 0, err
		}
		freed = append(freed, children...)
	}
	if err := s.keepRevFloor(tx); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	s.notify(Change{Changed: freed, Removed: removed})
	return len(removed), nil
}

// markDeleted records the deletion at the next revision, in the delete's
// transaction, so a device's next pull hears of it.
func (s *Store) markDeleted(tx *sql.Tx, kind, sessionID string) error {
	_, err := tx.Exec(`INSERT INTO deleted_sessions (agent, session_id, rev) VALUES (?, ?, ?)
		ON CONFLICT (agent, session_id) DO UPDATE SET rev = excluded.rev`, kind, sessionID, s.rev.Add(1))
	return err
}

// querier is a *sql.DB or a *sql.Tx.
type querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

// selectChats runs a query whose columns are agent and session_id.
func selectChats(db querier, query string, args ...any) ([]ChatID, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []ChatID
	for rows.Next() {
		var kind, sessionID string
		if err := rows.Scan(&kind, &sessionID); err != nil {
			return nil, err
		}
		ids = append(ids, chatID(kind, sessionID))
	}
	return ids, rows.Err()
}

// dropChatState removes one deleted chat's marks, events and voice number, and frees
// the chats it started back to the drawer. Only that chat's: one missing from
// the cache may be not yet re-imported, and its state is still the user's.
func (s *Store) dropChatState(tx *sql.Tx, kind, sessionID string) (freed []ChatID, err error) {
	if _, err := tx.Exec(`DELETE FROM state.chat_marks WHERE agent = ? AND session_id = ?`, kind, sessionID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM state.chat_events WHERE agent = ? AND session_id = ?`, kind, sessionID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM state.voice_numbers WHERE agent = ? AND session_id = ?`, kind, sessionID); err != nil {
		return nil, err
	}
	parent := string(chatID(kind, sessionID))
	freed, err = selectChats(tx, `SELECT agent, session_id FROM state.chat_marks WHERE parent_id = ?`, parent)
	if err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE state.chat_marks SET parent_id = NULL WHERE parent_id = ?`, parent); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`DELETE FROM state.chat_marks WHERE resolved_at IS NULL AND pinned_at IS NULL AND parent_id IS NULL AND title IS NULL`); err != nil {
		return nil, err
	}
	for _, child := range freed {
		childKind, childSession, _ := child.split()
		if err := s.bumpRev(tx, childKind, childSession); err != nil {
			return nil, err
		}
	}
	return freed, nil
}
