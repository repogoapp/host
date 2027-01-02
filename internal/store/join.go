package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatswitch"
)

// A boundary that changed cannot safely be widened to the new end of a file.
var ErrBoundary = errors.New("chat transcript boundary changed")

// RecordedTool keeps the originating provider on cached calls. A page can
// start in the middle of any range, after its provider's divider.
type RecordedTool struct {
	agent.ToolCall
	Source agent.Kind `json:"source_agent,omitempty"`
}

type history struct {
	entry     Entry
	rows      []row
	active    []agent.Event
	missing   bool
	switching bool
	// fresh is whether the outgoing file is the one its cached rows came from,
	// so rows that differ were only read another way.
	fresh     bool
	startedAt int64
}

func (h *history) marker(r ChatSession, kind ChatEventType, payload any) {
	data, _ := json.Marshal(payload)
	text, _ := json.Marshal(ChatEvent{Type: kind, Data: data})
	ev := agent.Event{Kind: agent.EventChatEvent, At: r.StartedAt, Text: string(text)}
	h.entry.Events = append(h.entry.Events, ev)
	h.rows = append(h.rows, unchainedRows([]agent.Event{ev})...)
}

// visit is a session's events as one range of a chat reads them.
type visit struct {
	events []agent.Event
	rows   []row
	// lost has no way left to tell its events from the rest of the file.
	lost bool
}

func visitOf(events []agent.Event) visit { return visit{events: events, rows: eventRows(events)} }

// holds reports whether the first n rows are the ones chain was taken over.
func (v visit) holds(n int, chain *int64) bool {
	return chain != nil && n <= len(v.rows) && chainOf(v.rows, n) == *chain
}

// asLeft is the session as r left it. A result that arrives after the cut
// can fold onto a row before it; the file up to the size saved at the cut
// still reads as it did, and the chain proves it.
func (r ChatSession) asLeft(now visit, source Entry) (visit, bool) {
	if now.holds(*r.EndIndex, r.EndChain) {
		return now, true
	}
	if source.At == nil || r.EndSize == nil {
		return visit{}, false
	}
	events, err := source.At(*r.EndSize)
	if err != nil {
		return visit{}, false
	}
	then := visitOf(events)
	return then, then.holds(*r.EndIndex, r.EndChain)
}

// follows reports whether v goes on from before's first n rows, telling a
// late result, which leaves every row in its place, from a rewrite.
func (v visit) follows(before visit, n int) bool {
	if n > len(before.rows) || n > len(v.rows) {
		return false
	}
	for i := range n {
		a, b := before.rows[i], v.rows[i]
		if a.kind != b.kind || a.turn != b.turn || a.text != b.text || a.at != b.at {
			return false
		}
		if a.tool == b.tool {
			continue
		}
		was, is := before.events[i].Tool, v.events[i].Tool
		if a.kind != string(agent.EventToolResult) || was == nil || is == nil || was.CallID == "" || was.CallID != is.CallID {
			return false
		}
	}
	return true
}

// since is the first event made at or after at. Agents only add to a session,
// so times part its visits however its file is parsed.
func (v visit) since(at int64) int {
	for i, e := range v.events {
		if e.At >= at {
			return i
		}
	}
	return len(v.events)
}

// refit finds r's events by time once the file reads another way than when
// its bounds were saved, as after a parser change. A closed range needs the
// file as the chat left it: what it holds now can have been added elsewhere.
func (r *ChatSession) refit(now visit, source Entry, from, to int64, after int) (visit, bool) {
	if r.EndIndex != nil {
		if source.At == nil || r.EndSize == nil || source.Meta.SizeBytes < *r.EndSize {
			return visit{}, false
		}
		events, err := source.At(*r.EndSize)
		if err != nil {
			return visit{}, false
		}
		now = visitOf(events)
	}
	start := min(r.StartIndex, len(now.rows))
	if start > 0 && from > 0 {
		start = now.since(from)
	}
	start = max(start, after)
	if r.EndIndex != nil {
		end := now.since(to)
		if end < start || end == start && *r.EndIndex > r.StartIndex {
			return visit{}, false
		}
		chain := chainOf(now.rows, end)
		r.EndIndex, r.EndChain = &end, &chain
	}
	r.StartIndex, r.StartChain = start, chainOf(now.rows, start)
	return now, true
}

// visits is each range's session as the chat left it, or empty where its
// source is missing. Nothing appended to a file after a cut shows in them.
// With mend, a range that no longer matches its file is refit in ranges, or
// marked lost; without, it is ErrBoundary.
func visits(ranges []ChatSession, sources map[ChatID]Entry, before *savedHistory, mend bool) ([]visit, error) {
	out := make([]visit, len(ranges))
	raw := make(map[ChatID]visit)
	left := make(map[ChatID]visit) // each session as its last closed range read it
	seen := make(map[ChatID]int)
	for i, r := range ranges {
		if r.Position != i || (r.EndIndex == nil) != (i == len(ranges)-1) {
			return nil, ErrBoundary
		}
		source, ok := sources[r.Session]
		if !ok {
			continue
		}
		if source.Meta.Agent != r.Session.Kind() || source.Meta.ID != r.Session.SessionID() {
			return nil, ErrBoundary
		}
		now, ok := raw[r.Session]
		if !ok {
			now = visitOf(source.Events)
			raw[r.Session] = now
		}
		prior, returned := left[r.Session]
		was, fits := now, true
		if r.EndIndex != nil {
			was, fits = r.asLeft(now, source)
		}
		fits = fits && r.StartIndex >= seen[r.Session] && (was.holds(r.StartIndex, &r.StartChain) ||
			returned && prior.holds(r.StartIndex, &r.StartChain) && was.follows(prior, r.StartIndex))
		if !fits && !mend {
			return nil, fmt.Errorf("%w at position %d", ErrBoundary, i)
		}
		from, to := r.StartedAt, int64(0)
		if i == 0 {
			from = before.end()
		}
		if r.EndIndex != nil {
			to = ranges[i+1].StartedAt
		}
		// Agents only add to a file, so one with fewer rows than an earlier
		// range left was read while being written. The next read has them.
		if r.EndIndex == nil && len(now.rows) < seen[r.Session] {
			return nil, fmt.Errorf("%w at position %d: the file was read half-written", ErrBoundary, i)
		}
		// Rows that match can still lack one read after them, from before the cut.
		if !fits || mend && r.EndIndex != nil && was.since(to) > *r.EndIndex {
			fitted := r
			if v, ok := fitted.refit(now, source, from, to, seen[r.Session]); ok {
				r, was, ranges[i] = fitted, v, fitted
			} else if !fits {
				out[i].lost = true
				continue
			}
		}
		end := len(was.rows)
		if r.EndIndex != nil {
			end = *r.EndIndex
		}
		seen[r.Session], left[r.Session] = end, was
		out[i] = visit{events: was.events[:end], rows: was.rows[:end]}
	}
	return out, nil
}

// VisitEvents is each range's session from its first event to the range's end,
// as the chat shows it, for a handoff to read.
func VisitEvents(ranges []ChatSession, sources map[ChatID]Entry) ([][]agent.Event, error) {
	all, err := visits(ranges, sources, nil, false)
	if err != nil {
		return nil, err
	}
	out := make([][]agent.Event, len(all))
	for i, v := range all {
		out[i] = v.events
	}
	return out, nil
}

// Bounds refer to the parsed native file, before host markers or scoped ids.
// before is a fork's history from before its own first range, if it has one.
// mend is visits'.
func assemble(ranges []ChatSession, sources map[ChatID]Entry, before *savedHistory, mend bool) (history, error) {
	var h history
	each, err := visits(ranges, sources, before, mend)
	if err != nil {
		return history{}, err
	}
	size := len(ranges) - 1
	for _, r := range ranges {
		n := len(sources[r.Session].Events)
		if r.EndIndex != nil {
			n = min(n, *r.EndIndex)
		}
		size += max(n-r.StartIndex, 1)
	}
	if before != nil {
		size += max(len(before.rows), 1)
	}
	h.rows = make([]row, 0, size)
	h.entry.Events = make([]agent.Event, 0, size)
	alias := ranges[0].Session
	switch {
	case before == nil:
	case len(before.rows) == 0:
		h.missingBefore(ranges[0])
	default:
		h.rows = append(h.rows, before.rows...)
		h.entry.Events = append(h.entry.Events, before.events...)
	}
	for i, r := range ranges {
		if i > 0 {
			// Preserve the exact marker bytes for ranges without a model snapshot.
			var payload any = r.Session.Kind()
			if r.FromModel != nil && r.ToModel != nil {
				payload = SwitchEvent{
					From: SwitchEndpoint{Agent: ranges[i-1].Session.Kind(), Model: *r.FromModel},
					To:   SwitchEndpoint{Agent: r.Session.Kind(), Model: *r.ToModel},
				}
			}
			h.marker(r, ChatEventSwitch, payload)
		}
		source, ok := sources[r.Session]
		if !ok || each[i].lost {
			if r.EmptyRange() {
				continue
			}
			h.missing = true
			// Retain any cached tail. With no cache, a fresh head can
			// consist solely of its switch marker until the first send.
			if r.EndIndex != nil || r.StartIndex > 0 {
				h.marker(r, ChatEventMissing, r.Session.Kind())
			}
			continue
		}
		rows, events := each[i].rows, each[i].events[r.StartIndex:]
		h.entry.Events = append(h.entry.Events, events...)
		if r.EndIndex == nil {
			h.active = events
			h.entry.Meta = source.Meta
			h.entry.DeferSearch = source.DeferSearch
		}
		// Counts the visits before a fork too: their ids are scoped the same way.
		prefix := strconv.Itoa(len(ranges[0].Before)+i) + ":"
		for j, ev := range events {
			v := rows[r.StartIndex+j]
			if i > 0 {
				if ev.TurnID != "" {
					v.turn = prefix + ev.TurnID
				}
				if ev.Tool != nil {
					call := RecordedTool{ToolCall: *ev.Tool, Source: source.Meta.Agent}
					if call.CallID != "" {
						call.CallID = prefix + call.CallID
					}
					b, err := json.Marshal(call)
					if err != nil {
						return history{}, err
					}
					v.tool = string(b)
				}
			}
			h.rows = append(h.rows, v)
		}
	}
	// The first alias owns the drawer row. A closed file's later title,
	// timestamps and model must not change that row.
	h.entry.Meta.Agent, h.entry.Meta.ID = alias.Kind(), alias.SessionID()
	h.entry.Meta.Title = ""
	if h.entry.Meta.UpdatedAt.IsZero() {
		h.entry.Meta.UpdatedAt = time.UnixMilli(ranges[len(ranges)-1].StartedAt)
	}
	return h, nil
}

// The first range keeps ids that clients already hold. Its native ids
// must never be mistaken for scoped ids in a later range.
func (h *history) checkIDs() error {
	first := true
	turns, calls := map[string]bool{}, map[string]bool{}
	for _, r := range h.rows {
		if first && r.kind == string(agent.EventChatEvent) {
			first = false
			if len(turns) == 0 && len(calls) == 0 {
				return nil
			}
		}
		if id, ok := r.turn.(string); ok && strings.Contains(id, ":") {
			if first {
				turns[id] = true
			} else if turns[id] {
				return ErrBoundary
			}
		}
		if tool, ok := r.tool.(string); ok && (first || len(calls) > 0) {
			var call struct {
				CallID string `json:"call_id"`
			}
			if err := json.Unmarshal([]byte(tool), &call); err != nil {
				return err
			}
			if first && strings.Contains(call.CallID, ":") {
				calls[call.CallID] = true
			} else if !first && calls[call.CallID] {
				return ErrBoundary
			}
		}
	}
	return nil
}

// SyncJoined refreshes one conversation. The sweep may have read its files
// while another switch was being committed.
func (s *Store) SyncJoined(id ChatID, position int, sources map[ChatID]Entry) error {
	b, err := s.newBatch()
	if err != nil {
		return err
	}
	defer b.Close()
	ranges, err := chatSessions(b.tx, id)
	if err != nil {
		return err
	}
	if position < 1 || len(ranges) != position+1 {
		return chatswitch.ErrStale
	}
	return b.writeHistory(id, ranges, sources, false, false)
}

func (b *batch) writeHistory(id ChatID, ranges []ChatSession, sources map[ChatID]Entry, switching, fresh bool) error {
	root := ranges[0]
	before := b.s.before(root)
	saved := slices.Clone(ranges)
	h, err := assemble(ranges, sources, before, !switching)
	if err != nil {
		return err
	}
	if err := b.saveBounds(id, saved, ranges); err != nil {
		return err
	}
	if h.missing {
		if switching {
			return ErrBoundary
		}
		if _, ok := sources[ranges[len(ranges)-1].Session]; ok {
			if err := h.cachedPrefix(b.tx, root.Session); err != nil {
				return err
			}
		} else {
			var cached bool
			err = b.tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM sessions WHERE agent=? AND session_id=? AND synced_at>0)`,
				root.Session.Kind(), root.Session.SessionID()).Scan(&cached)
			if err != nil || cached {
				return err
			}
			h.entry.Meta.Cwd = sources[root.Session].Meta.Cwd
			if before != nil {
				h.entry.Meta.Cwd = before.cwd
			}
		}
	}
	if err := h.checkIDs(); err != nil {
		return err
	}
	h.switching, h.fresh = switching, fresh
	if h.entry.Meta.Title, err = keptTitle(b.tx, root.Session); err != nil {
		return err
	}
	_, changed, err := b.syncEntry(h.entry, root.StartedAt, &h)
	if err != nil {
		return err
	}
	if h.entry.Meta.Title == "" {
		if err := b.keepTitle(root.Session); err != nil {
			return err
		}
	}
	if switching {
		b.s.routeMu.Lock()
		err = b.tx.Commit()
		if err == nil {
			ids := make([]ChatID, len(ranges))
			for i, r := range ranges {
				ids[i] = r.Session
			}
			b.s.routeSessions(ids)
		}
		b.s.routeMu.Unlock()
	} else {
		err = b.tx.Commit()
	}
	if err != nil {
		return err
	}
	if changed {
		change := Change{Changed: []ChatID{root.Session}}
		if switching {
			change.Switched = root.Session
		}
		b.s.notify(change)
	}
	return nil
}

// A watched file supplies only the active range. Closed sources may be
// offline. Keep their exact cached rows, including missing-history markers.
func (h *history) cachedPrefix(tx *sql.Tx, alias ChatID) error {
	var sid int64
	var cut sql.NullInt64
	err := tx.QueryRow(`SELECT sid,(SELECT max(idx) FROM events WHERE sid=sessions.sid
		AND kind=? AND json_extract(text,'$.type')=?)
		FROM sessions WHERE agent=? AND session_id=? AND synced_at>0`,
		agent.EventChatEvent, ChatEventSwitch, alias.Kind(), alias.SessionID()).Scan(&sid, &cut)
	if err == sql.ErrNoRows || err == nil && !cut.Valid {
		return nil
	}
	if err != nil {
		return err
	}
	messages, err := readEvents(tx, eventSelect+` AND idx<=? ORDER BY idx`, sid, cut.Int64)
	if err != nil {
		return err
	}
	prefix := make([]agent.Event, 0, len(messages))
	var tools []string
	for _, m := range messages {
		if m.Kind == string(agent.EventChatEvent) {
			var ev ChatEvent
			if err := json.Unmarshal([]byte(m.Text), &ev); err != nil {
				return err
			}
			if ev.Type == ChatEventFork {
				continue
			}
		}
		prefix = append(prefix, agent.Event{Kind: agent.EventKind(m.Kind), Text: m.Text, At: m.At, TurnID: m.Turn})
		tools = append(tools, m.Tool)
	}
	rows := unchainedRows(prefix)
	for i, tool := range tools {
		if tool != "" {
			rows[i].tool = tool
		}
	}
	h.rows = append(rows, h.rows[len(h.rows)-len(h.active):]...)
	h.entry.Events = append(prefix, h.active...)
	return nil
}

// The open file has no end stamp. Compare it with the last imported
// tail, including scoped turn and tool ids, before allowing deletion.
func (s *Store) HeadUnchanged(ranges []ChatSession, e Entry) (bool, error) {
	alias := ranges[0].Session
	tx, err := s.db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var fp Fingerprint
	var hash int64
	var count int
	err = tx.QueryRow("SELECT updated_at,size_bytes,event_count,content_hash FROM sessions WHERE agent=? AND session_id=? AND synced_at>0",
		alias.Kind(), alias.SessionID()).Scan(&fp.UpdatedAt, &fp.SizeBytes, &count, &hash)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil || !Unchanged(fp, e.Meta) {
		return false, err
	}
	head := ranges[len(ranges)-1]
	h, err := assemble(ranges, map[ChatID]Entry{head.Session: e}, s.before(ranges[0]), false)
	if errors.Is(err, ErrBoundary) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if h.missing {
		if err := h.cachedPrefix(tx, alias); err != nil {
			return false, err
		}
	}
	stmt, err := tx.Prepare(chatEventsQuery)
	if err != nil {
		return false, err
	}
	defer stmt.Close()
	own, err := chatEventRows(stmt, string(alias.Kind()), alias.SessionID())
	if err != nil {
		return false, err
	}
	rows := chained(withChatEvents(h.rows, own))
	return len(rows) == count && chainOf(rows, count) == hash, nil
}
