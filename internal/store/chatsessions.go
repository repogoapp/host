package store

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/ids"
)

// Only native session aliases contain a colon. A bare key must still
// match a stored root before it can name a chat.
func (id ChatID) assigned() bool {
	return id != "" && !strings.Contains(string(id), ":")
}

// ChatAlias returns the stable key used by saved clients, marks and live rooms.
// Native callers can arrive before the first import, so their key passes
// through without a query. An assigned id must have an initial session.
func (s *Store) ChatAlias(id ChatID) (ChatID, error) {
	if !id.assigned() {
		return id, nil
	}
	return readSession(id, s.db.QueryRow(`SELECT agent, session_id FROM state.chat_sessions
		WHERE chat_id = ? AND position = 0`, id))
}

func readSession(id ChatID, row *sql.Row) (ChatID, error) {
	var kind, sessionID string
	err := row.Scan(&kind, &sessionID)
	if err == sql.ErrNoRows {
		return "", fmt.Errorf("%w: chat %q", ErrNotFound, id)
	}
	if err != nil {
		return "", err
	}
	return chatID(kind, sessionID), nil
}

// ResolveChatID accepts an assigned id or any session in the chat.
// Reads never assign an id: a stale link must not create a chat.
func (s *Store) ResolveChatID(id ChatID) (ChatID, error) {
	var assigned ChatID
	var err error
	if id.assigned() {
		err = s.db.QueryRow(`SELECT chat_id FROM state.chat_sessions WHERE chat_id = ? AND position = 0`, id).Scan(&assigned)
	} else {
		kind, sessionID, parseErr := id.parts()
		if parseErr != nil {
			return "", parseErr
		}
		// A return to an agent may match several ranges of the same chat.
		err = s.db.QueryRow(`SELECT root.chat_id FROM state.chat_sessions root
			WHERE root.position = 0 AND root.chat_id IN (
				SELECT chat_id FROM state.chat_sessions WHERE agent = ? AND session_id = ?
			)`, kind, sessionID).Scan(&assigned)
	}
	if err == sql.ErrNoRows {
		return "", fmt.Errorf("%w: chat %q", ErrNotFound, id)
	}
	return assigned, err
}

// Resolve the first session and read the current one in a single snapshot.
func (s *Store) CurrentSession(id ChatID) (ChatID, error) {
	const current = `SELECT agent, session_id FROM state.chat_sessions
		WHERE end_idx IS NULL AND chat_id = `
	if id.assigned() {
		return readSession(id, s.db.QueryRow(current+"?", id))
	}
	kind, sessionID, err := id.parts()
	if err != nil {
		return "", err
	}
	return readSession(id, s.db.QueryRow(current+`(SELECT chat_id FROM state.chat_sessions
		WHERE agent = ? AND session_id = ? AND position = 0)`, kind, sessionID))
}

// ChatSession is a half-open range of a provider transcript. Only the
// current session lacks an end index and its matching prefix hash.
type ChatSession struct {
	Session    ChatID
	Position   int
	StartedAt  int64
	StartIndex int
	StartChain int64
	EndIndex   *int
	EndChain   *int64
	EndSize    *int64
	EndMtime   *int64
	FromModel  *string
	ToModel    *string
	// Forked marks the first range of a fork with a file of earlier history.
	// Before is the agents whose whole visits the file holds, in order.
	Forked bool
	Before []agent.Kind
}

// EmptyRange has no transcript to recover even after a cache rebuild.
func (r ChatSession) EmptyRange() bool {
	return r.EndIndex != nil && *r.EndIndex == 0 && r.EndSize != nil && *r.EndSize == 0
}

// ChatSessions reads the ranges of an assigned chat in conversation order.
func (s *Store) ChatSessions(id ChatID) ([]ChatSession, error) {
	return chatSessions(s.db, id)
}

func chatSessions(db querier, id ChatID) ([]ChatSession, error) {
	rows, err := db.Query(`SELECT agent, session_id, position, started_at, start_idx, start_chain, end_idx, end_chain, end_size, end_mtime, from_model, to_model, before_agents
		FROM state.chat_sessions WHERE chat_id = ? ORDER BY position`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ranges []ChatSession
	for rows.Next() {
		var kind, sessionID string
		var r ChatSession
		var before sql.NullString
		if err := rows.Scan(&kind, &sessionID, &r.Position, &r.StartedAt, &r.StartIndex, &r.StartChain, &r.EndIndex, &r.EndChain, &r.EndSize, &r.EndMtime, &r.FromModel, &r.ToModel, &before); err != nil {
			return nil, err
		}
		r.Session = chatID(kind, sessionID)
		r.Forked = before.Valid
		for _, k := range strings.Fields(before.String) {
			r.Before = append(r.Before, agent.Kind(k))
		}
		ranges = append(ranges, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ranges) == 0 {
		return nil, fmt.Errorf("%w: chat %q", ErrNotFound, id)
	}
	return ranges, nil
}

type newSession struct {
	kind, sessionID string
	createdAt       int64
}

// A fresh cache row can belong to a chat already known to state.db.
// Prepare once per batch so a full import doesn't compile SQL per chat.
func assignChatIDs(tx *sql.Tx, sessions []newSession) error {
	if len(sessions) == 0 {
		return nil
	}
	create, err := tx.Prepare(`INSERT INTO state.chat_sessions
		(chat_id, position, agent, session_id, started_at, start_idx, start_chain)
		SELECT ?1, 0, ?2, ?3, ?4, 0, ?5 WHERE NOT EXISTS (
			SELECT 1 FROM state.chat_sessions WHERE agent = ?2 AND session_id = ?3
		)`)
	if err != nil {
		return err
	}
	defer create.Close()
	for _, session := range sessions {
		id := ids.New()
		if _, err := create.Exec(id, session.kind, session.sessionID, session.createdAt, emptyChain); err != nil {
			return fmt.Errorf("store: create chat: %w", err)
		}
	}
	return nil
}

// saveForkRoot starts a fork whose file has h, from where its session goes on.
func (s *Store) saveForkRoot(id ChatID, h *EarlierHistory, chain int64) (ChatID, error) {
	kinds := make([]string, len(h.agents))
	for i, k := range h.agents {
		kinds[i] = string(k)
	}
	var assigned ChatID
	// A sweep can have listed the copy already, as a chat with no past.
	err := s.db.QueryRow(`INSERT INTO state.chat_sessions
		(chat_id, position, agent, session_id, started_at, start_idx, start_chain, before_agents) VALUES (?,0,?,?,?,?,?,?)
		ON CONFLICT (agent, session_id) WHERE position = 0 DO UPDATE SET started_at=excluded.started_at,
			start_idx=excluded.start_idx, start_chain=excluded.start_chain, before_agents=excluded.before_agents
		RETURNING chat_id`,
		ids.New(), id.Kind(), id.SessionID(), h.startedAt, h.skip, chain, strings.Join(kinds, " ")).Scan(&assigned)
	return assigned, err
}

func (s *Store) forgetRoot(id ChatID) error {
	_, err := s.db.Exec(`DELETE FROM state.chat_sessions WHERE position = 0 AND agent = ? AND session_id = ?`, id.Kind(), id.SessionID())
	return err
}

// Existing caches can predate either kind of identifier.
func (s *Store) identifyChats() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var joined bool
	if err := tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM state.chat_sessions WHERE position=1)`).Scan(&joined); err != nil {
		return err
	}
	s.hasJoined.Store(joined)
	if err := s.loadForks(tx); err != nil {
		return err
	}
	if joined {
		chats, err := s.joinedChats(tx)
		if err != nil {
			return err
		}
		for _, sessions := range chats {
			s.routeSessions(sessions)
		}
	}
	if err := backfillChatIDs(tx); err != nil {
		return err
	}
	if err := s.assignVoiceNumbers(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Unchanged transcripts and live placeholders can be skipped by every sweep.
// Only read their metadata, before the host admits requests.
func backfillChatIDs(tx *sql.Tx) error {
	rows, err := tx.Query(`SELECT s.agent, s.session_id, s.created_at FROM sessions s
		WHERE NOT EXISTS (SELECT 1 FROM state.chat_sessions c
			WHERE c.agent = s.agent AND c.session_id = s.session_id)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	var pending []newSession
	for rows.Next() {
		var m newSession
		if err := rows.Scan(&m.kind, &m.sessionID, &m.createdAt); err != nil {
			return err
		}
		pending = append(pending, m)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return assignChatIDs(tx, pending)
}

// Only an explicit delete retires the identity. A missing file may reappear.
func (s *Store) commitChatDelete(tx *sql.Tx, kind, sessionID string) error {
	sessions, err := selectChats(tx, `DELETE FROM state.chat_sessions WHERE chat_id = (
		SELECT chat_id FROM state.chat_sessions WHERE agent = ? AND session_id = ? AND position = 0
	) RETURNING agent, session_id`, kind, sessionID)
	if err != nil {
		return err
	}
	if len(sessions) == 0 {
		return ErrNotFound
	}
	if len(sessions) == 1 {
		return tx.Commit()
	}
	// Keep hooks in step with the commit, just as when switching.
	s.routeMu.Lock()
	defer s.routeMu.Unlock()
	if err := tx.Commit(); err != nil {
		return err
	}
	for _, id := range sessions {
		delete(s.routes, id)
	}
	return nil
}

// ReusableSession considers only the last visit to this agent. Even an
// append that normalizes to zero visible rows can change provider context.
func ReusableSession(ranges []ChatSession, kind agent.Kind, cwd string, sources map[ChatID]Entry) ChatID {
	for i := len(ranges) - 1; i >= 0; i-- {
		r := ranges[i]
		if r.Session.Kind() != kind {
			continue
		}
		e, ok := sources[r.Session]
		if !ok || e.Meta.Cwd != cwd || !r.Unchanged(e) {
			return ""
		}
		return r.Session
	}
	return ""
}

// Unchanged compares the entire closed file, including invisible appends.
func (r ChatSession) Unchanged(e Entry) bool {
	return r.EndIndex != nil && r.EndChain != nil && r.EndSize != nil && r.EndMtime != nil &&
		*r.EndIndex == len(e.Events) && *r.EndSize == e.Meta.SizeBytes && *r.EndMtime == e.Meta.UpdatedAt.UnixNano() &&
		*r.EndChain == chainOf(eventRows(e.Events), len(e.Events))
}

// CommitSwitch appends a range. Resuming a file must never reopen its
// earlier range or absorb work from outside the conversation.
func (s *Store) CommitSwitch(id ChatID, expected chatswitch.Head, target ChatID, at time.Time, sources map[ChatID]Entry, attempt *SwitchAttempt) error {
	var toModel string
	if attempt != nil {
		toModel = attempt.ToModel
	}
	resume := attempt != nil && attempt.Resume
	b, err := s.newBatch()
	if err != nil {
		return err
	}
	defer b.Close()
	ranges, err := chatSessions(b.tx, id)
	if err != nil {
		return err
	}
	first, last := ranges[0].Session, ranges[len(ranges)-1]
	if target.SessionID() == "" || at.IsZero() || last.EndIndex != nil {
		return ErrInvalid
	}
	now := chatswitch.State{Head: chatswitch.Head{Agent: last.Session.Kind(), Position: last.Position}}
	var cwd, fromModel string
	var cached Fingerprint
	err = b.tx.QueryRow(`SELECT status,cwd,model,updated_at,size_bytes,EXISTS(SELECT 1 FROM state.queued_turns WHERE chat_id=?)
		FROM sessions WHERE agent=? AND session_id=?`, first, first.Kind(), first.SessionID()).
		Scan(&now.Status, &cwd, &fromModel, &cached.UpdatedAt, &cached.SizeBytes, &now.Queued)
	if err == sql.ErrNoRows {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if attempt != nil && attempt.Reserved {
		now.Queued = false
		if now.Status == agent.ChatQueued {
			now.Status = agent.ChatIdle
		}
	}
	forked := attempt != nil && attempt.Fork
	change, err := chatswitch.Decide(now, expected, target.Kind(), true)
	if err != nil {
		return err
	}
	// A fork whose agent can't copy its session starts the same agent afresh.
	if !change && !forked {
		return ErrInvalid
	}
	out, ok := sources[last.Session]
	in, ready := sources[target]
	if !ok || !ready || in.Meta.Cwd != cwd || out.Meta.Cwd != cwd {
		return ErrBoundary
	}
	start, startChain := 0, int64(emptyChain)
	if resume {
		if !forked && ReusableSession(ranges, target.Kind(), cwd, sources) != target {
			return ErrBoundary
		}
		start = len(in.Events)
		startChain = chainOf(eventRows(in.Events), start)
	}
	var owned bool
	if err = b.tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM state.chat_sessions WHERE agent=? AND session_id=?
        AND (chat_id<>? OR end_idx IS NULL OR NOT ?))`,
		target.Kind(), target.SessionID(), id, resume).Scan(&owned); err != nil {
		return err
	}
	if owned {
		return chatswitch.ErrStale
	}
	end := len(out.Events)
	hash := chainOf(eventRows(out.Events), end)
	if _, err = b.tx.Exec(`UPDATE state.chat_sessions SET end_idx=?,end_chain=?,end_size=?,end_mtime=? WHERE chat_id=? AND position=?`,
		end, hash, out.Meta.SizeBytes, out.Meta.UpdatedAt.UnixNano(), id, last.Position); err != nil {
		return err
	}
	if fromModel == "" && len(out.Events) > last.StartIndex {
		fromModel = out.Meta.Model
	}
	if _, err = b.tx.Exec(`INSERT INTO state.chat_sessions (chat_id,position,agent,session_id,started_at,start_idx,start_chain,from_model,to_model)
  VALUES(?,?,?,?,?,?,?,?,?)`, id, last.Position+1, target.Kind(), target.SessionID(), at.UnixMilli(), start, startChain, fromModel, toModel); err != nil {
		return err
	}
	// Settings and any outstanding model reservation belong to the old provider.
	if _, err = b.tx.Exec(`UPDATE sessions SET context_used=0,context_size=0,model='',model_label='',model_at=0,
		model_turn_key='',permission_mode='',mode='',reasoning_level='',fast_mode=NULL,
		last_turn_key='',last_turn_started_at=NULL,last_turn_finished_at=NULL,status=?,status_at=0
		WHERE agent=? AND session_id=?`, agent.ChatUnknown, first.Kind(), first.SessionID()); err != nil {
		return err
	}
	ranges[len(ranges)-1].EndIndex = &end
	ranges[len(ranges)-1].EndChain = &hash
	ranges = append(ranges, ChatSession{Session: target, Position: last.Position + 1, StartedAt: at.UnixMilli(), StartIndex: start, StartChain: startChain, FromModel: &fromModel, ToModel: &toModel})
	if attempt != nil {
		if err := attempt.record(b.tx, id, last.Position+1, b.now); err != nil {
			return err
		}
	}
	s.hasJoined.Store(true)
	return b.writeHistory(id, ranges, sources, true, Unchanged(cached, out.Meta))
}

// saveBounds keeps the ranges visits refit, so everything that reads a chat's
// ranges agrees with its files again.
func (b *batch) saveBounds(id ChatID, saved, ranges []ChatSession) error {
	for i, r := range ranges {
		was := saved[i]
		if r.StartIndex == was.StartIndex && r.StartChain == was.StartChain && r.EndChain == was.EndChain {
			continue
		}
		if _, err := b.tx.Exec(`UPDATE state.chat_sessions SET start_idx=?,start_chain=?,end_idx=?,end_chain=? WHERE chat_id=? AND position=?`,
			r.StartIndex, r.StartChain, r.EndIndex, r.EndChain, id, r.Position); err != nil {
			return err
		}
	}
	return nil
}

// WatchSource resolves one drawer row without loading other conversations.
// A watch can start before discovery assigns an id to a new session.
func (s *Store) WatchSource(alias ChatID) (assigned ChatID, current ChatSession, err error) {
	single := ChatSession{Session: alias}
	if !s.hasJoined.Load() {
		return "", single, nil
	}
	var kind, sessionID string
	err = s.db.QueryRow(`SELECT head.chat_id,head.position,head.agent,head.session_id
        FROM state.chat_sessions root JOIN state.chat_sessions head ON head.chat_id=root.chat_id
        WHERE root.agent=? AND root.session_id=? AND root.position=0
        AND head.position>0 AND head.end_idx IS NULL`, alias.Kind(), alias.SessionID()).Scan(&assigned, &current.Position, &kind, &sessionID)
	if err == sql.ErrNoRows {
		return "", single, nil
	}
	if err != nil {
		return "", ChatSession{}, err
	}
	current.Session = chatID(kind, sessionID)
	return assigned, current, nil
}

// JoinedChats lists only multi-session chats, in source order per chat.
// The partial index on position one keeps single-session hosts cheap.
func (s *Store) JoinedChats() (map[ChatID][]ChatID, error) { return s.joinedChats(s.db) }

func (s *Store) joinedChats(q querier) (map[ChatID][]ChatID, error) {
	if !s.hasJoined.Load() {
		return nil, nil
	}
	rows, err := q.Query(`SELECT chat_id,agent,session_id FROM state.chat_sessions WHERE chat_id IN
		(SELECT chat_id FROM state.chat_sessions WHERE position=1) ORDER BY chat_id,position`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out map[ChatID][]ChatID
	for rows.Next() {
		var id ChatID
		var kind, sessionID string
		if err := rows.Scan(&id, &kind, &sessionID); err != nil {
			return nil, err
		}
		if out == nil {
			out = make(map[ChatID][]ChatID)
		}
		out[id] = append(out[id], chatID(kind, sessionID))
	}
	return out, rows.Err()
}

// A sweep or a previous watch may still submit one raw session after the
// cut. It must not replace the joined row or create a second drawer entry.
func (s *Store) JoinedSource(native ChatID) bool {
	_, joined := s.route(native)
	return joined
}

// A closed session can continue in a terminal. Empty suppresses those
// callbacks even when the native id still names the drawer row.
func (s *Store) HookAlias(native ChatID) ChatID {
	alias, _ := s.route(native)
	return alias
}

func (s *Store) route(native ChatID) (ChatID, bool) {
	if !s.hasJoined.Load() {
		return native, false
	}
	s.routeMu.RLock()
	alias, ok := s.routes[native]
	s.routeMu.RUnlock()
	if !ok {
		return native, false
	}
	return alias, true
}

// Called during startup or with routeMu held through the switch commit.
func (s *Store) routeSessions(sessions []ChatID) {
	if s.routes == nil {
		s.routes = make(map[ChatID]ChatID)
	}
	for _, id := range sessions[:len(sessions)-1] {
		s.routes[id] = ""
	}
	s.routes[sessions[len(sessions)-1]] = sessions[0]
}

// A missing file cannot erase a cached reply. The handoff must still be
// the last event and the file must never have contributed any bytes.
const emptyHead = `SELECT status FROM sessions s
	WHERE agent=? AND session_id=? AND size_bytes=0 AND EXISTS (
	SELECT 1 FROM events WHERE sid=s.sid AND idx=s.event_count-1
	AND kind=? AND json_extract(text,'$.type')=?)`

func (s *Store) EmptyHead(alias ChatID) (bool, error) {
	return idleEmpty(s.db.QueryRow(emptyHead, alias.Kind(), alias.SessionID(), agent.EventChatEvent, ChatEventSwitch))
}

func idleEmpty(row *sql.Row) (bool, error) {
	var status agent.ChatStatus
	err := row.Scan(&status)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return !status.Active(), err
}

// A provider can allocate an id before writing its first line. Bind the
// replacement to that same range so the retry adds no second switch marker.
func (s *Store) ReplaceEmptyHead(id, alias ChatID, head ChatSession, dest ChatID, attempt SwitchAttempt) error {
	if head.Position < 1 || head.Session.Kind() != dest.Kind() || dest.SessionID() == "" {
		return ErrInvalid
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	ok, err := idleEmpty(tx.QueryRow(emptyHead, alias.Kind(), alias.SessionID(), agent.EventChatEvent, ChatEventSwitch))
	if err != nil {
		return err
	}
	if !ok {
		return chatswitch.ErrStale
	}
	res, err := tx.Exec(`UPDATE state.chat_sessions SET session_id=?
		WHERE chat_id=? AND position=? AND agent=? AND session_id=? AND start_idx=0 AND end_idx IS NULL
		AND EXISTS (SELECT 1 FROM state.chat_sessions WHERE chat_id=? AND position=0 AND agent=? AND session_id=?)
		AND NOT EXISTS (SELECT 1 FROM state.chat_sessions WHERE agent=? AND session_id=? AND (chat_id<>? OR position<>?))
		AND (? OR NOT EXISTS (SELECT 1 FROM state.queued_turns WHERE chat_id=?))`,
		dest.SessionID(), id, head.Position, head.Session.Kind(), head.Session.SessionID(),
		id, alias.Kind(), alias.SessionID(), dest.Kind(), dest.SessionID(), id, head.Position, attempt.Reserved, alias)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return chatswitch.ErrStale
	}
	if err := attempt.record(tx, id, head.Position, time.Now().UnixMilli()); err != nil {
		return err
	}
	s.routeMu.Lock()
	err = tx.Commit()
	if err == nil {
		delete(s.routes, head.Session)
		s.routes[dest] = alias
	}
	s.routeMu.Unlock()
	if err == nil {
		s.notify(Change{Changed: []ChatID{alias}, Switched: alias})
	}
	return err
}
