// Package store is the host's SQLite: cache.db, normalized sessions rebuilt
// from transcripts (never the source of truth), and state.db, what the user
// made, which no transcript holds. A session is replaced wholesale
// with a bumped `generation`, and rows are keyed by position because parser
// ids regenerate on rebuild.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/sqlitedb"
)

type Store struct {
	db *sql.DB

	// Set before the first join commits. False saves every ordinary import
	// and status hook a query on a host with only single-session chats.
	hasJoined atomic.Bool
	// Terminal display frames arrive many times per second. Resolve their
	// native ids without querying SQLite or scanning other chats.
	routeMu sync.RWMutex
	routes  map[ChatID]ChatID

	// The sync surface, seeded once at Open. See sync.go.
	epoch  string
	rev    atomic.Int64
	syncMu sync.Mutex

	// Forks with a file of earlier history, by session, under routeMu. last
	// is the file read last, which a live chat reads on every flush.
	forks struct {
		dir   string
		chats map[ChatID]ChatID
		last  atomic.Pointer[savedHistory]
	}

	// Told what each commit did to the chat list; see notify.go.
	onChange func(Change)

	// state.db's tables and columns state.sql doesn't name, kept rather than dropped.
	kept []string

	// Told each recorded status, for the agent clock; see notify.go.
	onStatus func(StatusChange)

	// Whether two stored rows reach a phone as the same row; see SameRow.
	sameRow func(kind string, old, new Message) bool
}

// SameRow sets how the import tells a rewritten row a phone must reload from
// one it can keep: stored rows carry a tool's output, the rows a phone holds
// do not, so only the host's wire builder knows. Set before the first write;
// without it every rewritten row counts as changed.
func (s *Store) SameRow(fn func(kind string, old, new Message) bool) { s.sameRow = fn }

// Kept is state.db's tables and columns state.sql doesn't name: a newer host's,
// kept after an update rolled back. The host logs them.
func (s *Store) Kept() []string { return s.kept }

// schemaVersion fingerprints schema in PRAGMA user_version, so a cache built by
// any other schema is deleted and reparsed rather than migrated.
var schemaVersion = func() int32 {
	h := fnv.New32a()
	h.Write([]byte(schema))
	return int32(h.Sum32()&0x7fffffff) | 1
}()

// The files Open keeps in its directory, one per lifetime: the cache is
// deleted and rebuilt when its schema changes; state is never deleted.
const (
	CacheFile = "cache.db"
	StateFile = "state.db"
)

// Open opens state.db and cache.db in dir, with state attached to the cache's
// connection as `state`. synchronous=NORMAL for the cache because FULL let an
// initial sync dirty gigabytes and get the process killed on a disk-write limit.
func Open(dir string) (*Store, error) {
	statePath := filepath.Join(dir, StateFile)
	kept, err := openState(statePath)
	if err != nil {
		return nil, fmt.Errorf("store: open state: %w", err)
	}
	db, err := openCurrent(filepath.Join(dir, CacheFile), statePath)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, kept: kept}
	s.forks.dir = filepath.Join(dir, ForksDir)
	if err := s.openSync(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.forgetOutsideTurns(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.identifyChats(); err != nil {
		db.Close()
		return nil, err
	}
	if err := s.listPlaceholders(); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

// openCurrent opens the cache at path, replacing a file whose schema is not
// this one's. Only the cache's own files go; state.db is attached, not owned.
func openCurrent(path, statePath string) (*sql.DB, error) {
	db := connect(path, statePath)
	var version int32
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		db.Close()
		return nil, err
	}
	if version == schemaVersion {
		return db, nil
	}
	db.Close()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	db = connect(path, statePath)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	if _, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, schemaVersion)); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

// connect opens the cache with state attached, in the connect hook so a
// replaced connection has it too.
func connect(path, statePath string) *sql.DB {
	db := sqlitedb.Open(path, append([]string{
		"PRAGMA synchronous=NORMAL",
		"PRAGMA busy_timeout=5000",
		"PRAGMA temp_store=MEMORY",
		// Negative is KiB of page cache rather than a page count: 64MB.
		"PRAGMA cache_size=-64000",
	}, attachState(statePath)...)...)
	// SQLite has a single writer; a second connection only invites SQLITE_BUSY.
	db.SetMaxOpenConns(1)
	return db
}

// marks is n comma-separated SQL placeholders.
func marks(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

func anys[T any](values []T) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

func (s *Store) Close() error { return s.db.Close() }

// Entry is one session and its normalized events.
type Entry struct {
	Meta   session.Meta
	Events []agent.Event

	// At reads the session as it stood at a size in bytes, for a chat that
	// left it there. Nil when the caller can't.
	At func(size int64) ([]agent.Event, error)

	// DeferSearch leaves the chat's search row to the next sweep's
	// IndexStale: a live flush writes too often to rebuild it each time.
	DeferSearch bool
}

// Fingerprint is what a session looked like at its last sync.
type Fingerprint struct {
	UpdatedAt int64
	SizeBytes int64
}

// Fingerprints loads every synced session's freshness marker in one query, so a
// resync can skip unchanged files without a round trip each.
func (s *Store) Fingerprints() (map[string]Fingerprint, error) {
	rows, err := s.db.Query(`SELECT agent, session_id, updated_at, size_bytes FROM sessions`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := map[string]Fingerprint{}
	for rows.Next() {
		var kind, id string
		var fp Fingerprint
		if err := rows.Scan(&kind, &id, &fp.UpdatedAt, &fp.SizeBytes); err != nil {
			return nil, err
		}
		out[key(kind, id)] = fp
	}
	return out, rows.Err()
}

// Unchanged reports whether a session on disk matches what was last synced.
func Unchanged(fp Fingerprint, meta session.Meta) bool {
	return fp.SizeBytes == meta.SizeBytes && fp.UpdatedAt == meta.UpdatedAt.UnixMilli()
}

// FingerprintOf is meta's session as it was at its last sync; false when the
// cache has not synced it.
func (s *Store) FingerprintOf(meta session.Meta) (Fingerprint, bool, error) {
	var fp Fingerprint
	err := s.db.QueryRow(`SELECT updated_at, size_bytes FROM sessions WHERE agent = ? AND session_id = ? AND synced_at > 0`,
		string(meta.Agent), meta.ID).Scan(&fp.UpdatedAt, &fp.SizeBytes)
	if err == sql.ErrNoRows {
		return Fingerprint{}, false, nil
	}
	return fp, err == nil, err
}

// Key names a session in Fingerprints and Prune.
func Key(meta session.Meta) string { return key(string(meta.Agent), meta.ID) }

func key(kind, id string) string { return kind + "\x00" + id }

// Counts returns row totals, for reporting.
func (s *Store) Counts() (sessions, events int64, err error) {
	if err = s.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&sessions); err != nil {
		return
	}
	err = s.db.QueryRow(`SELECT COUNT(*) FROM events`).Scan(&events)
	return
}

// forgetOutsideTurns reads every chat a CLI outside this host left active as
// unknown: its next hook or transcript line says where it stands. A turn this
// host ran ended with the process; InterruptOrphans marks it interrupted. How
// a settled turn ended stays. Each row gets a new revision, or a phone holding
// it would keep showing it working.
func (s *Store) forgetOutsideTurns() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ids, err := selectChats(tx, `SELECT agent, session_id FROM sessions WHERE status IN (`+marks(len(agent.ActiveStatuses))+`)
		AND last_turn_key NOT LIKE ?`, append(anys(agent.ActiveStatuses), ManagerTurnPrefix+"%")...)
	if err != nil {
		return err
	}
	for _, id := range ids {
		kind, sessionID, _ := id.split()
		if _, err := tx.Exec(`UPDATE sessions SET status = ?, rev = ? WHERE agent = ? AND session_id = ?`,
			agent.ChatUnknown, s.rev.Add(1), kind, sessionID); err != nil {
			return err
		}
	}
	return tx.Commit()
}
