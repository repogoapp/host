package approvals

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/repogoapp/host/internal/sqlitedb"
)

// storeVersion is the shape of approvals.db. Nothing in the file is precious
// (an open question dies with its asker, the rest is history), so a change of
// shape drops the table and starts over.
const storeVersion = 2

// keepFor is how long a settled approval stays, with what the user typed.
const keepFor = 30 * 24 * time.Hour

const storeSchema = `
CREATE TABLE IF NOT EXISTS approvals (
	id           TEXT PRIMARY KEY,
	key          TEXT,              -- a workflow's (plugin, run, step); NULL otherwise
	asker        TEXT NOT NULL,     -- the name the sheet shows
	source       TEXT NOT NULL,     -- who asked, uniquely; never sent
	device_id    TEXT,              -- the one device asked, whose tap raised it; NULL is every device
	title        TEXT NOT NULL,
	method       TEXT,
	input        TEXT,              -- JSON, as sent
	path         TEXT,
	options      TEXT NOT NULL,     -- JSON
	card         TEXT,
	opened_at    INTEGER NOT NULL,  -- ms
	expires_at   INTEGER NOT NULL,  -- ms
	status       TEXT NOT NULL,     -- open | allowed | denied | expired | cancelled
	option       TEXT,
	state        TEXT,              -- JSON; the card's values that came back
	answered_by  TEXT,              -- the device
	ended_at     INTEGER,           -- ms; NULL while open
	collected_at INTEGER            -- ms; when the asker took the answer
);
CREATE INDEX IF NOT EXISTS approvals_status ON approvals(status);
CREATE UNIQUE INDEX IF NOT EXISTS approvals_open_key ON approvals(key) WHERE key IS NOT NULL AND status = 'open';
`

const statusOpen = "open"

// Store is every approval asked and how each ended: the copy an answer is
// checked against, and the record that it was answered once.
type Store struct {
	db *sql.DB
	// cleared is when old approvals were last deleted; add reads it under the
	// service's lock.
	cleared time.Time
}

// OpenStore opens the approvals at path. What was open when the host last
// stopped and has no key is cancelled: its asker stopped with the host.
func OpenStore(path string, now time.Time) (*Store, error) {
	db := sqlitedb.Open(path, "PRAGMA busy_timeout=5000", "PRAGMA synchronous=NORMAL")
	s := &Store{db: db}
	if err := s.prepare(now); err != nil {
		db.Close()
		return nil, fmt.Errorf("approvals: open %s: %w", path, err)
	}
	return s, nil
}

func (s *Store) prepare(now time.Time) error {
	var version int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	if version != storeVersion {
		if _, err := s.db.Exec(`DROP TABLE IF EXISTS approvals`); err != nil {
			return err
		}
	}
	if _, err := s.db.Exec(storeSchema); err != nil {
		return err
	}
	if _, err := s.db.Exec(`PRAGMA user_version = ` + strconv.Itoa(storeVersion)); err != nil {
		return err
	}
	if _, err := s.db.Exec(`UPDATE approvals SET status = ?, ended_at = ? WHERE status = ? AND key IS NULL`,
		string(Cancelled), now.UnixMilli(), statusOpen); err != nil {
		return err
	}
	return s.clear(now)
}

// clear deletes what ended more than keepFor ago.
func (s *Store) clear(now time.Time) error {
	if _, err := s.db.Exec(`DELETE FROM approvals WHERE ended_at < ?`, now.Add(-keepFor).UnixMilli()); err != nil {
		return err
	}
	s.cleared = now
	return nil
}

func (s *Store) Close() error { return s.db.Close() }

// add saves an approval as it opens. A host runs for weeks, so the old ones
// are cleared here too, at most hourly.
func (s *Store) add(a Approval) error {
	if now := time.UnixMilli(a.OpenedAt); now.Sub(s.cleared) > time.Hour {
		if err := s.clear(now); err != nil {
			return err
		}
	}
	options, err := json.Marshal(a.Options)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO approvals
		(id, asker, source, device_id, title, method, input, path, options, card, opened_at, expires_at, status)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		a.ID, a.Asker, a.From, text(a.To), a.Title, text(a.Method), text(string(a.Input)), text(a.Path), string(options), text(a.Card),
		a.OpenedAt, a.ExpiresAt, statusOpen)
	return err
}

// settle ends an open approval with a, once: settled is false when it had
// already ended, and the answer returned is then the one it ended with.
func (s *Store) settle(id string, a Answer, at time.Time) (ended Answer, settled bool, err error) {
	state, err := json.Marshal(a.State)
	if err != nil {
		return Answer{}, false, err
	}
	if len(a.State) == 0 {
		state = nil
	}
	res, err := s.db.Exec(`UPDATE approvals SET status = ?, option = ?, state = ?, answered_by = ?, ended_at = ?
		WHERE id = ? AND status = ?`,
		string(a.Decision), text(a.Option), text(string(state)), text(a.By), at.UnixMilli(), id, statusOpen)
	if err != nil {
		return Answer{}, false, err
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return a, true, nil
	}
	ended, err = s.ended(id)
	return ended, false, err
}

// ended is how a settled approval ended; ErrNotFound for one that never was
// or has been cleared.
func (s *Store) ended(id string) (Answer, error) {
	var status string
	var option, state, by sql.NullString
	err := s.db.QueryRow(`SELECT status, option, state, answered_by FROM approvals WHERE id = ?`, id).
		Scan(&status, &option, &state, &by)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && status == statusOpen) {
		return Answer{}, ErrNotFound
	}
	if err != nil {
		return Answer{}, err
	}
	a := Answer{Decision: Decision(status), Option: option.String, By: by.String}
	if state.Valid {
		if err := json.Unmarshal([]byte(state.String), &a.State); err != nil {
			return Answer{}, err
		}
	}
	return a, nil
}

// collected marks that the asker took id's answer.
func (s *Store) collected(id string, at time.Time) error {
	_, err := s.db.Exec(`UPDATE approvals SET collected_at = ? WHERE id = ?`, at.UnixMilli(), id)
	return err
}

// text is s for a column that is NULL when there is nothing to say.
func text(s string) any {
	if s == "" {
		return nil
	}
	return s
}
