package store

import (
	"cmp"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/modelname"
)

var (
	// ErrNotFound is a chat this cache does not hold, which is routine: the
	// sweep may not have reached it.
	ErrNotFound = errkind.New(errkind.NotFound, "store: no such chat")

	// ErrInvalid is a malformed chat id, cursor, or query: the caller's mistake.
	ErrInvalid = errkind.New(errkind.Invalid, "store: invalid request")
)

// Reading for clients. Sync is a cursor, not a merge: the host is the only
// writer, `idx` makes a page idempotent, and `generation` bumps on a wholesale
// replace so a client restarts at 0 instead of splicing onto stale rows.

// ChatID names a conversation by its assigned id or its agent:session alias.
// Kind and SessionID apply only to a provider-qualified session.
type ChatID string

func chatID(kind, sessionID string) ChatID { return ChatID(agent.ChatID(agent.Kind(kind), sessionID)) }

func (c ChatID) split() (kind, sessionID string, ok bool) {
	k, sessionID, ok := agent.SplitChatID(string(c))
	return string(k), sessionID, ok
}

// Kind is the agent the chat belongs to; empty when malformed.
func (c ChatID) Kind() agent.Kind {
	kind, _, _ := c.split()
	return agent.Kind(kind)
}

// SessionID is the provider's own id for the chat; empty when malformed.
func (c ChatID) SessionID() string {
	_, sessionID, _ := c.split()
	return sessionID
}

// parts is split with a malformed id as ErrInvalid.
func (c ChatID) parts() (kind, sessionID string, err error) {
	kind, sessionID, ok := c.split()
	if !ok {
		return "", "", fmt.Errorf("%w: malformed chat id %q", ErrInvalid, c)
	}
	return kind, sessionID, nil
}

// Chat is one row in the client's list.
type Chat struct {
	ID ChatID `json:"id"`

	// Which machine this chat lives on, stamped by the transport rather than
	// stored: identity belongs to the host, not a disposable cache. On every row
	// so a client can merge several hosts into one list.
	HostID string `json:"host_id,omitempty"`

	Agent              string           `json:"agent"`
	Title              string           `json:"title"`
	CWD                string           `json:"cwd"`
	CreatedAt          int64            `json:"created_at"`
	UpdatedAt          int64            `json:"updated_at"`
	ActivityAt         int64            `json:"activity_at"` // see sessions.activity_at in schema.go
	Status             agent.ChatStatus `json:"status"`
	StatusAt           int64            `json:"status_at"`
	LastTurnStartedAt  *int64           `json:"last_turn_started_at"`
	LastTurnFinishedAt *int64           `json:"last_turn_finished_at"`

	// The newest turn's summary, its final message's opening: the inbox row's line.
	Summary string `json:"summary,omitempty"`

	// Derived from the newest saved user event for the inbox preview.
	LastUserMessagePreview string `json:"last_user_message_preview,omitempty"`

	// Where this row stands on the store's one revision counter; see sync.go.
	Revision int64 `json:"revision"`

	// When the user marked the chat's work done. Nil is live. A resolved chat
	// leaves the inbox but keeps its history; activity in it clears the mark.
	ResolvedAt *int64 `json:"resolved_at,omitempty"`

	// When the user pinned the chat to the top of the list. Nil is unpinned.
	PinnedAt *int64 `json:"pinned_at,omitempty"`

	// The chat whose agent started this one; empty for a chat the user
	// started. A chat with a parent is listed under it, not in the drawer.
	ParentID ChatID `json:"parent_id,omitempty"`

	// How full the context was on the newest request and the window it was
	// measured against. Omitted when unknown; Claude never writes a size, so
	// ContextUsed without ContextSize is normal there.
	ContextUsed int64 `json:"context_used,omitempty"`
	ContextSize int64 `json:"context_size,omitempty"`

	// The provider's id for the newest request's model; omitted when unknown.
	Model string `json:"model,omitempty"`
	// What a phone shows for Model; see Stamp.
	ModelLabel string `json:"model_label,omitempty"`

	// What the newest turn ran with, read from the transcript; omitted when
	// unknown. The same names and values chats.send takes.
	PermissionMode string `json:"permission_mode,omitempty"`
	Mode           string `json:"mode,omitempty"`
	ReasoningLevel string `json:"reasoning_level,omitempty"`
	FastMode       *bool  `json:"fast_mode,omitempty"`

	// How the voice agent names the chat on this host; see voice.go. A phone
	// puts its environment letter in front ("A-1027").
	VoiceNumber int64 `json:"voice_number,omitempty"`

	// How many turns wait in the chat's queue, and the version of that queue
	// (queue.go): a device refetches chats.queue only when the version moves,
	// since the row is resent on every flush of a running turn.
	QueuedCount   int   `json:"queued_count,omitempty"`
	QueueRevision int64 `json:"queue_revision,omitempty"`

	// Under a search, the words around the hit in the chat's prompts and
	// replies, each matched word marked ⟪…⟫; empty when the title matched.
	Match string `json:"match,omitempty"`
	// The index of the prompt or reply Match was cut from, where the phone
	// opens the chat; nil when the title matched.
	MatchIndex *int `json:"match_index,omitempty"`
	// Search relevance: exact title (1), all terms in title (2), conversation (3).
	SearchRank int `json:"search_rank,omitempty"`
}

// Stamp adds what the cache does not store, for a row leaving this host: the
// host it lives on, and what a phone shows for its model when the agent did
// not name it.
func (c *Chat) Stamp(host string, modelLabel func(agent.Kind, string) string) {
	c.HostID = host
	// A label saved as the CLI wrote it (an Antigravity chat's "Orchestrator
	// (Neon)") reads as the picker's row does.
	c.ModelLabel = modelname.Display(cmp.Or(c.ModelLabel, modelLabel(agent.Kind(c.Agent), c.Model)))
}

// Message is one normalized event.
type Message struct {
	Index int    `json:"index"`
	Kind  string `json:"kind"`
	Turn  string `json:"turn,omitempty"`
	Text  string `json:"text,omitempty"`
	Tool  string `json:"tool,omitempty"`

	// Unix milliseconds; zero when the transcript line carried none.
	At int64 `json:"at,omitempty"`
}

// Page is a slice of one chat's transcript plus what the client needs to ask
// for the next one.
type Page struct {
	ActiveAgent   string `json:"active_agent,omitempty"`
	AgentPosition int    `json:"agent_position,omitempty"`

	ChatID ChatID    `json:"chat_id"`
	Events []Message `json:"events"`

	// Where the conversation is happening.
	Cwd   string `json:"cwd"`
	Agent string `json:"agent"`

	// Generation the rows came from. A client whose held generation differs
	// must drop everything it has for this chat and refetch from index 0.
	Generation int64 `json:"generation"`

	// CacheEpoch names the cache the rows came from; set on an Open page only.
	// A rebuilt cache numbers generations again, so a Cursor carries both.
	CacheEpoch string `json:"cache_epoch,omitempty"`

	// Total in the transcript, so a client can show progress and know whether
	// it has reached the end without a second round trip.
	EventCount int `json:"event_count"`

	// NextIndex is what to send as `since_index` next time. Equal to EventCount
	// once the client is caught up.
	NextIndex int `json:"next_index"`

	// FirstIndex is the lowest index in this page, and what to send as
	// `before_index` to walk further back. A chat is read from the bottom, so
	// paging upward needs its own cursor — NextIndex only goes forward.
	FirstIndex int `json:"first_index"`

	// HasBefore is false once index 0 is on screen, so a client knows when to
	// stop asking rather than discovering it from an empty page.
	HasBefore bool `json:"has_before"`
}

// ChatQuery is how a client wants its inbox read: which pile, in what order,
// over which projects. The same shape RepoGo's inbox prefs describe, so the
// two apps' lists can be told apart by data alone.
type ChatQuery struct {
	Limit int

	// Cursor is the opaque token the previous page returned; empty starts over.
	Cursor string

	// Cwd narrows to one project; Cwds to a set (the inbox's project filter).
	// Empty is every project on the host.
	Cwd  string
	Cwds []string

	// Resolved picks the done pile (true), the live one (false), or both (nil).
	Resolved *bool

	// Agent narrows to one agent's chats; empty is every agent.
	Agent string

	// Parent lists the chats one chat's agent started. Empty leaves every
	// started chat out, as the drawer does, unless Search is set.
	Parent ChatID

	// Search narrows to chats whose title, prompts and replies hold every
	// word of the text (search.go); empty matches everything. Search orders by
	// relevance then descending activity, regardless of Sort and Order.
	Search string

	Sort  ChatSort
	Order ChatOrder
}

type ChatSort string

const (
	// The chat's activity_at: the last prompt, or the reply ending after it.
	SortActivity ChatSort = "activity"
	// The chat's created_at, which never moves, so a row keeps its place.
	SortCreated ChatSort = "created"
	SortTitle   ChatSort = "title"
)

type ChatOrder string

const (
	OrderDesc ChatOrder = "desc"
	OrderAsc  ChatOrder = "asc"
)

// ChatPage is one page of the inbox plus the token for the next.
type ChatPage struct {
	Chats      []Chat
	NextCursor string
}

// chatSelect reads chat rows with what state.db holds for them (marks, voice
// numbers, the queue's count and version), for queryChats.
const chatSelect = `
SELECT 0 AS search_rank, s.agent, s.session_id, s.title, s.summary,
  COALESCE((SELECT e.text FROM events e WHERE e.sid = s.sid AND e.kind = 'user_message' ORDER BY e.idx DESC LIMIT 1), ''), s.cwd, s.created_at, s.updated_at, s.activity_at, s.context_used, s.context_size, s.model, s.model_label, s.permission_mode, s.mode, s.reasoning_level, s.fast_mode, s.status, s.status_at, s.last_turn_started_at, s.last_turn_finished_at, m.resolved_at, m.pinned_at, COALESCE(m.parent_id, ''), s.rev, COALESCE(v.number, 0),
  (SELECT COUNT(*) FROM state.queued_turns t WHERE t.chat_id = s.agent || ':' || s.session_id), COALESCE(q.rev, 0), COALESCE(h.agent, s.agent)
FROM sessions s LEFT JOIN state.chat_marks m ON m.agent = s.agent AND m.session_id = s.session_id
LEFT JOIN state.voice_numbers v ON v.agent = s.agent AND v.session_id = s.session_id
LEFT JOIN state.chat_queues q ON q.chat_id = s.agent || ':' || s.session_id
LEFT JOIN state.chat_sessions root ON root.agent=s.agent AND root.session_id=s.session_id AND root.position=0
LEFT JOIN state.chat_sessions h ON h.chat_id=root.chat_id AND h.end_idx IS NULL AND h.position>0`

func (s *Store) queryChats(query string, args ...any) ([]Chat, error) {
	return readChats(s.db, query, args...)
}

// readChats is queryChats on a connection or a transaction.
func readChats(db querier, query string, args ...any) ([]Chat, error) {
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: read chats: %w", err)
	}
	defer rows.Close()

	var out []Chat
	for rows.Next() {
		var c Chat
		var agent, sessionID string
		if err := rows.Scan(&c.SearchRank, &agent, &sessionID, &c.Title, &c.Summary, &c.LastUserMessagePreview, &c.CWD,
			&c.CreatedAt, &c.UpdatedAt, &c.ActivityAt, &c.ContextUsed, &c.ContextSize, &c.Model, &c.ModelLabel, &c.PermissionMode, &c.Mode, &c.ReasoningLevel, &c.FastMode, &c.Status, &c.StatusAt,
			&c.LastTurnStartedAt, &c.LastTurnFinishedAt, &c.ResolvedAt, &c.PinnedAt, &c.ParentID, &c.Revision, &c.VoiceNumber,
			&c.QueuedCount, &c.QueueRevision, &c.Agent); err != nil {
			return nil, err
		}
		c.LastUserMessagePreview = previewOf(promptWords(c.LastUserMessagePreview))
		c.ID = chatID(agent, sessionID)
		out = append(out, c)
	}
	return out, rows.Err()
}

// Chat pages hold defaultChats rows unless asked, and never more than maxChats.
const (
	defaultChats = 50
	maxChats     = 500
)

// withDefaults fills an unset sort, order and limit, refuses unknown ones, and
// trims the search.
func (q ChatQuery) withDefaults() (ChatQuery, error) {
	q.Search = strings.TrimSpace(q.Search)
	q.Limit = clamp(q.Limit, defaultChats, maxChats)
	switch q.Sort {
	case "":
		q.Sort = SortActivity
	case SortActivity, SortCreated, SortTitle:
	default:
		return q, fmt.Errorf("%w: unknown sort %q", ErrInvalid, q.Sort)
	}
	switch q.Order {
	case "":
		q.Order = OrderDesc
	case OrderDesc, OrderAsc:
	default:
		return q, fmt.Errorf("%w: unknown order %q", ErrInvalid, q.Order)
	}
	return q, nil
}

// cursorAt includes relevance for searches so paging cannot skip between rank groups.
func (q ChatQuery) cursorAt(c Chat) string {
	if q.Search != "" {
		return fmt.Sprintf("%d\n%s\n%d", c.SearchRank, c.ID.SessionID(), c.ActivityAt)
	}
	switch q.Sort {
	case SortTitle:
		return c.ID.SessionID() + "\n" + c.Title
	case SortCreated:
		return c.ID.SessionID() + "\n" + strconv.FormatInt(c.CreatedAt, 10)
	default:
		return c.ID.SessionID() + "\n" + strconv.FormatInt(c.ActivityAt, 10)
	}
}

// Chats lists conversations under a query, paged by keyset rather than offset
// so a chat that changes mid-scroll does not skip or repeat rows. session_id
// breaks ties, or two rows sharing a key could loop the cursor forever.
func (s *Store) Chats(q ChatQuery) (ChatPage, error) {
	q, err := q.withDefaults()
	if err != nil {
		return ChatPage{}, err
	}
	if q.Search != "" {
		q.Sort, q.Order = SortActivity, OrderDesc
	}
	limit := q.Limit
	key := "s.activity_at"
	switch q.Sort {
	case SortTitle:
		key = "s.title"
	case SortCreated:
		key = "s.created_at"
	}
	cmp, dir := "<", "DESC"
	if q.Order == OrderAsc {
		cmp, dir = ">", "ASC"
	}

	query := chatSelect
	args := []any{}
	where := []string{}
	match := ""
	if q.Search != "" {
		match = searchMatch(q.Search)
		if match == "" {
			return ChatPage{Chats: []Chat{}}, nil
		}
		query = `WITH search AS MATERIALIZED (
			SELECT rowid AS sid, CASE
			WHEN lower(title) = lower(?) THEN 1
			WHEN rowid IN (SELECT rowid FROM chat_search WHERE title MATCH ?) THEN 2
			ELSE 3 END AS rank
			FROM chat_search WHERE chat_search MATCH ?
		) ` + strings.Replace(chatSelect, "0 AS search_rank", "search.rank AS search_rank", 1) + ` JOIN search ON search.sid = s.sid`
		args = append(args, indexText(strings.TrimSpace(q.Search)), match, match)
	}
	switch {
	case q.Resolved == nil:
	case *q.Resolved:
		where = append(where, `m.resolved_at IS NOT NULL`)
	default:
		where = append(where, `m.resolved_at IS NULL`)
	}
	if q.Cursor != "" {
		cursor := q.Cursor
		rank := 0
		if q.Search != "" {
			value, rest, ok := strings.Cut(cursor, "\n")
			parsed, err := strconv.Atoi(value)
			if !ok || err != nil || parsed < 1 || parsed > 3 {
				return ChatPage{}, fmt.Errorf("%w: malformed search cursor", ErrInvalid)
			}
			rank, cursor = parsed, rest
		}
		sessionID, keyValue, ok := strings.Cut(cursor, "\n")
		if !ok {
			return ChatPage{}, fmt.Errorf("%w: malformed cursor", ErrInvalid)
		}
		var after any = keyValue
		if q.Sort != SortTitle {
			n, err := strconv.ParseInt(keyValue, 10, 64)
			if err != nil {
				return ChatPage{}, fmt.Errorf("%w: malformed cursor", ErrInvalid)
			}
			after = n
		}
		// Row-value comparison: strictly past the last row in sort order, ties
		// broken the same way the ORDER BY does.
		if q.Search != "" {
			where = append(where, `(search.rank > ? OR (search.rank = ? AND (s.activity_at, s.session_id) < (?, ?)))`)
			args = append(args, rank, rank, after, sessionID)
		} else {
			where = append(where, fmt.Sprintf(`(%s, s.session_id) %s (?, ?)`, key, cmp))
			args = append(args, after, sessionID)
		}
	}
	if q.Cwd != "" {
		where = append(where, `s.cwd = ?`)
		args = append(args, q.Cwd)
	}
	if len(q.Cwds) > 0 {
		where = append(where, `s.cwd IN (`+marks(len(q.Cwds))+`)`)
		args = append(args, anys(q.Cwds)...)
	}
	if q.Agent != "" {
		where = append(where, `COALESCE(h.agent,s.agent) = ?`)
		args = append(args, q.Agent)
	}
	switch {
	case q.Parent != "":
		where = append(where, `m.parent_id = ?`)
		args = append(args, string(q.Parent))
	case q.Search == "":
		where = append(where, `m.parent_id IS NULL`)
	}
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, ` AND `)
	}
	order := ""
	if q.Search != "" {
		order = "search.rank ASC, "
	}
	query += fmt.Sprintf(` ORDER BY %s%s %s, s.session_id %s LIMIT ?`, order, key, dir, dir)
	args = append(args, limit)

	out, err := s.queryChats(query, args...)
	if err != nil {
		return ChatPage{}, err
	}
	if match != "" {
		if err := s.addMatches(out, match); err != nil {
			return ChatPage{}, err
		}
	}
	page := ChatPage{Chats: out}
	if page.Chats == nil {
		page.Chats = []Chat{}
	}
	// A short page is the end; a full one may be, and the client finds out by
	// asking, which costs one empty round trip only at the very bottom.
	if n := len(out); n == limit {
		page.NextCursor = q.cursorAt(out[n-1])
	}
	return page, nil
}

// Roots is every distinct folder a chat has run in or the user picked, most
// recent first: the filesystem family's allowed set.
func (s *Store) Roots() ([]string, error) {
	rows, err := s.db.Query(
		`SELECT cwd FROM (
		   SELECT cwd, activity_at AS at FROM sessions WHERE cwd != ''
		   UNION ALL
		   SELECT path, picked_at FROM state.project_marks WHERE picked_at IS NOT NULL)
		 GROUP BY cwd ORDER BY MAX(at) DESC`)
	if err != nil {
		return nil, fmt.Errorf("store: roots: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var cwd string
		if err := rows.Scan(&cwd); err != nil {
			return nil, err
		}
		out = append(out, cwd)
	}
	return out, rows.Err()
}

// Find is the first of dirs that Roots would list, "" when none is. Asked by
// folder, so a project's thousands of chats are not read.
func (s *Store) Find(dirs []string) (string, error) {
	values := strings.TrimSuffix(strings.Repeat("(?),", len(dirs)), ",")
	var root string
	err := s.db.QueryRow(
		`SELECT column1 FROM (VALUES `+values+`)
		 WHERE EXISTS (SELECT 1 FROM sessions WHERE cwd = column1)
		    OR EXISTS (SELECT 1 FROM state.project_marks WHERE path = column1 AND picked_at IS NOT NULL)
		 LIMIT 1`, anys(dirs)...).Scan(&root)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("store: find root: %w", err)
	}
	return root, nil
}

// Active is every chat working or waiting on the user, as the Live Activity
// counts them after a restart.
func (s *Store) Active() ([]Chat, error) {
	return s.queryChats(chatSelect+` WHERE s.status IN (`+marks(len(agent.ActiveStatuses))+`)`, anys(agent.ActiveStatuses)...)
}

// Info returns one chat's row without any events — the address a caller needs
// to act on it: which agent, which folder, which provider session to resume.
func (s *Store) Info(id ChatID) (Chat, error) {
	agent, sessionID, err := id.parts()
	if err != nil {
		return Chat{}, err
	}
	chats, err := s.queryChats(chatSelect+` WHERE s.agent = ? AND s.session_id = ?`, agent, sessionID)
	if err != nil {
		return Chat{}, err
	}
	if len(chats) == 0 {
		return Chat{}, fmt.Errorf("%w: chat %q", ErrNotFound, id)
	}
	return chats[0], nil
}

// Tail returns the last `limit` events, where a transcript opens; paging
// forward from 0 would need a dozen round trips to reach the end.
func (s *Store) Tail(id ChatID, limit int) (page Page, err error) {
	err = s.inRead(func(r reader) error {
		page, err = backward(r, id, -1, limit)
		return err
	})
	return page, err
}

// Before returns the `limit` events immediately preceding beforeIdx — what
// scrolling up asks for.
func (s *Store) Before(id ChatID, beforeIdx, limit int) (page Page, err error) {
	err = s.inRead(func(r reader) error {
		if beforeIdx <= 0 {
			// Nothing precedes index 0. Answering with the tail instead would
			// silently jump the user back to the bottom.
			page, _, err = header(r, id)
			return err
		}
		page, err = backward(r, id, beforeIdx, limit)
		return err
	})
	return page, err
}

// Messages returns one chat's events from sinceIdx forward.
func (s *Store) Messages(id ChatID, sinceIdx, limit int) (page Page, err error) {
	err = s.inRead(func(r reader) error {
		page, err = forward(r, id, sinceIdx, limit)
		return err
	})
	return page, err
}

// ChatCursor is what a device holds of one chat: every saved row before
// NextIndex, of Generation, from the cache CacheEpoch names. A rebuilt cache
// numbers generations again, so the epoch tells two of them apart.
type ChatCursor struct {
	CacheEpoch string `json:"cache_epoch" doc:"The page's cache_epoch"`
	Generation int64  `json:"generation" doc:"The page's generation"`
	NextIndex  int    `json:"next_index" doc:"The index after the last row held"`
}

// Open is what a device opening or resuming a chat reads, all in one
// transaction so a sync between the reads cannot pair one generation's
// header with another's rows: the rows after have, or the newest limit when
// have is nil or no longer holds (reset), and the chat's row.
func (s *Store) Open(id ChatID, have *ChatCursor, limit int) (page Page, chat Chat, reset bool, err error) {
	err = s.inRead(func(r reader) error {
		head, _, err := header(r, id)
		if err != nil {
			return err
		}
		if have != nil && have.CacheEpoch == s.epoch && have.Generation == head.Generation &&
			have.NextIndex >= 0 && have.NextIndex <= head.EventCount {
			page, err = forward(r, id, have.NextIndex, limit)
		} else {
			reset = have != nil
			page, err = backward(r, id, -1, limit)
		}
		if err != nil {
			return err
		}
		page.CacheEpoch = s.epoch
		agent, sessionID, _ := id.parts()
		chats, err := readChats(r, chatSelect+` WHERE s.agent = ? AND s.session_id = ?`, agent, sessionID)
		if err != nil {
			return err
		}
		if len(chats) == 0 {
			return fmt.Errorf("%w: chat %q", ErrNotFound, id)
		}
		chat = chats[0]
		return nil
	})
	return page, chat, reset, err
}

// reader is the database or one transaction on it.
type reader interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// inRead runs f in one read transaction. f must read only through r: the
// cache has one connection, which the transaction holds.
func (s *Store) inRead(f func(r reader) error) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: begin read: %w", err)
	}
	defer tx.Rollback()
	return f(tx)
}

// forward reads one chat's events from sinceIdx on.
func forward(r reader, id ChatID, sinceIdx, limit int) (Page, error) {
	page, sid, err := header(r, id)
	if err != nil {
		return Page{}, err
	}
	sinceIdx = max(sinceIdx, 0)
	page.Events, err = readEvents(r, eventSelect+` AND idx >= ? ORDER BY idx LIMIT ?`, sid, sinceIdx, pageLimit(limit))
	if err != nil {
		return Page{}, err
	}
	page.NextIndex, page.FirstIndex = sinceIdx, sinceIdx
	if n := len(page.Events); n > 0 {
		page.FirstIndex, page.NextIndex = page.Events[0].Index, page.Events[n-1].Index+1
	}
	page.HasBefore = page.FirstIndex > 0
	return page, nil
}

// ToolCalls returns the call and result rows of one chat's tool calls named
// by callIDs, in transcript order: what a tool sheet shows.
func (s *Store) ToolCalls(id ChatID, callIDs []string) ([]Message, error) {
	_, sid, err := s.header(id)
	if err != nil || len(callIDs) == 0 {
		return []Message{}, err
	}
	args := []any{sid}
	for _, callID := range callIDs {
		args = append(args, callID)
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(callIDs)), ",")
	return s.events(eventSelect+` AND kind IN ('tool_call', 'tool_result')
		AND json_extract(tool, '$.call_id') IN (`+marks+`) ORDER BY idx`, args...)
}

// header loads a chat's counters and surrogate key without any events.
func (s *Store) header(id ChatID) (Page, int64, error) { return header(s.db, id) }

func header(r reader, id ChatID) (Page, int64, error) {
	agent, sessionID, err := id.parts()
	if err != nil {
		return Page{}, 0, err
	}
	page := Page{ChatID: id, Agent: agent}
	var sid int64
	err = r.QueryRow(
		`SELECT s.sid,s.generation,s.event_count,s.cwd,coalesce(h.agent,''),coalesce(h.position,0)
 FROM sessions s LEFT JOIN state.chat_sessions root ON root.agent=s.agent AND root.session_id=s.session_id AND root.position=0
 LEFT JOIN state.chat_sessions h ON h.chat_id=root.chat_id AND h.end_idx IS NULL AND h.position>0
 WHERE s.agent = ? AND s.session_id = ?`,
		agent, sessionID).Scan(&sid, &page.Generation, &page.EventCount, &page.Cwd, &page.ActiveAgent, &page.AgentPosition)
	if err == sql.ErrNoRows {
		return Page{}, 0, fmt.Errorf("%w: chat %q", ErrNotFound, id)
	}
	if err != nil {
		return Page{}, 0, fmt.Errorf("store: load chat: %w", err)
	}
	page.NextIndex = page.EventCount
	return page, sid, nil
}

// backward selects the last `limit` events below beforeIdx, or of the whole
// transcript when negative. Selected DESC so SQLite stops early, then reversed.
func backward(r reader, id ChatID, beforeIdx, limit int) (Page, error) {
	page, sid, err := header(r, id)
	if err != nil {
		return Page{}, err
	}
	query := eventSelect
	args := []any{sid}
	if beforeIdx >= 0 {
		query += ` AND idx < ?`
		args = append(args, beforeIdx)
	}
	query += ` ORDER BY idx DESC LIMIT ?`
	args = append(args, pageLimit(limit))
	if page.Events, err = readEvents(r, query, args...); err != nil {
		return Page{}, err
	}
	slices.Reverse(page.Events)
	if page.Events, err = toTurnStart(r, sid, page.Events); err != nil {
		return Page{}, err
	}

	if len(page.Events) == 0 {
		page.FirstIndex = max(beforeIdx, 0)
		return page, nil
	}
	page.FirstIndex = page.Events[0].Index
	page.NextIndex = page.Events[len(page.Events)-1].Index + 1
	page.HasBefore = page.FirstIndex > 0
	return page, nil
}

// maxTurnReach bounds how far toTurnStart reaches back; a turn longer than
// this still opens mid-reply rather than shipping it whole.
const maxTurnReach = 1000

// toTurnStart widens a backward page so it opens on its first reply's prompt
// or turn_started row. Cut mid-reply, the client holds a reply it cannot time
// ("Worked for …") until the next page up brings the rows that start it.
func toTurnStart(r reader, sid int64, events []Message) ([]Message, error) {
	if len(events) == 0 {
		return events, nil
	}
	first := events[0].Index
	if kind := agent.EventKind(events[0].Kind); kind == agent.EventUserMessage || kind == agent.EventTurnStarted ||
		kind == agent.EventAgentTurn || (kind == agent.EventChatEvent && rangeMarker(events[0].Text)) {
		return events, nil
	}
	var start int
	err := r.QueryRow(
		`SELECT idx FROM events WHERE sid = ? AND idx < ? AND idx >= ?
         AND (kind IN (?, ?, ?) OR CASE WHEN kind=? THEN json_extract(text,'$.type') IN (?, ?) ELSE 0 END)
		 ORDER BY idx DESC LIMIT 1`,
		sid, first, first-maxTurnReach, string(agent.EventUserMessage), string(agent.EventTurnStarted),
		string(agent.EventAgentTurn), string(agent.EventChatEvent), ChatEventSwitch, ChatEventMissing).Scan(&start)
	if err == sql.ErrNoRows {
		return events, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: find turn start: %w", err)
	}
	head, err := readEvents(r, eventSelect+` AND idx >= ? AND idx < ? ORDER BY idx`, sid, start, first)
	if err != nil {
		return nil, err
	}
	return append(head, events...), nil
}

// Transcript pages hold defaultEvents rows unless asked, and never more than maxEvents.
const (
	defaultEvents = 200
	maxEvents     = 1000
)

func pageLimit(limit int) int { return clamp(limit, defaultEvents, maxEvents) }

// clamp is n, or fallback when unset, and never past most.
func clamp(n, fallback, most int) int {
	if n <= 0 {
		return fallback
	}
	return min(n, most)
}

// eventSelect reads one chat's events in Message's column order; callers append
// the rest of the WHERE clause.
const eventSelect = `SELECT idx, kind, COALESCE(turn,''), COALESCE(text,''), COALESCE(tool,''), COALESCE(at,0)
	FROM events WHERE sid = ?`

func (s *Store) events(query string, args ...any) ([]Message, error) {
	return readEvents(s.db, query, args...)
}

func readEvents(r reader, query string, args ...any) ([]Message, error) {
	rows, err := r.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: read events: %w", err)
	}
	defer rows.Close()
	out := []Message{}
	for rows.Next() {
		var m Message
		if err := rows.Scan(&m.Index, &m.Kind, &m.Turn, &m.Text, &m.Tool, &m.At); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}
