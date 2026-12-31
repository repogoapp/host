package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/ids"
	"github.com/repogoapp/host/internal/session"
)

// ForksDir holds a file for each fork whose session lacks part of its chat.
// The sync joins the two, so the cache can always be rebuilt from them. A
// file never changes, and goes only when its fork is deleted.
const ForksDir = "forks"

const forkFileVersion = 1

type forkFile struct {
	Version  int       `json:"version"`
	FromChat ChatID    `json:"from_chat"`
	Session  ChatID    `json:"session"`
	Cwd      string    `json:"cwd"`
	Events   []forkRow `json:"events"`
}

// forkRow is an event as the cache stores it, ids and all.
type forkRow struct {
	Kind string          `json:"kind"`
	Turn string          `json:"turn,omitempty"`
	Text string          `json:"text,omitempty"`
	Tool json.RawMessage `json:"tool,omitempty"`
	At   int64           `json:"at,omitempty"`
}

// EarlierHistory is what a chat shows from before its current agent's visit,
// which a fork of that agent's session would lack.
type EarlierHistory struct {
	fromChat ChatID
	// agents had the visits before the last divider in rows, one each. What
	// follows it belongs to the agent the fork starts from.
	agents    []agent.Kind
	rows      []forkRow
	skip      int
	startedAt int64
}

// Visits are the agents that had the chat, in order; the last has it now.
func Visits(ranges []ChatSession) []agent.Kind {
	out := append([]agent.Kind(nil), ranges[0].Before...)
	for _, r := range ranges {
		out = append(out, r.Session.Kind())
	}
	return out
}

// EarlierHistory reads what a fork of id at p has to keep besides the copied
// session, or nil when that session holds it all. p has a range to copy.
func (s *Store) EarlierHistory(id ChatID, p ForkPoint) (*EarlierHistory, error) {
	return s.historyToKeep(id, p, false)
}

// WholeHistory is all id shows up to p, for a fork no copied session starts.
func (s *Store) WholeHistory(id ChatID, p ForkPoint) (*EarlierHistory, error) {
	return s.historyToKeep(id, p, true)
}

func (s *Store) historyToKeep(id ChatID, p ForkPoint, whole bool) (out *EarlierHistory, err error) {
	err = s.inRead(func(r reader) error {
		ranges, err := chatSessions(r, id)
		if err != nil {
			return err
		}
		visits := Visits(ranges)
		if p.Visits > len(visits) || p.Range >= len(ranges) || p.Range < 0 && !whole {
			return ErrBoundary
		}
		visits = visits[:p.Visits]
		if len(visits) == 1 && !whole {
			return nil
		}
		root := ranges[0]
		stored, err := chatRows(r, root)
		if err != nil {
			return err
		}
		if !p.Whole() {
			if p.rows > len(stored) {
				return ErrBoundary
			}
			stored = stored[:p.rows]
		}
		h := &EarlierHistory{fromChat: root.Session, agents: visits[:len(visits)-1], startedAt: root.StartedAt}
		if !whole {
			h.skip = ranges[p.Range].StartIndex
		}
		visit := 0
		for _, m := range stored {
			if visit == len(h.agents) && !whole {
				break
			}
			event, err := m.chatEvent()
			if err != nil {
				return err
			}
			// state.db places these.
			if event == ChatEventFork {
				continue
			}
			row := forkRow{Kind: m.Kind, Turn: m.Turn, Text: m.Text, At: m.At}
			if visit == len(visits) {
				return errkind.ErrUnavailable.Errorf("the chat's history is still being read")
			}
			if m.Tool != "" {
				if row.Tool, err = recordedBy(visits[visit], m.Tool); err != nil {
					return err
				}
			}
			h.rows = append(h.rows, row)
			if event == ChatEventSwitch {
				visit++
			}
		}
		if visit != len(h.agents) || len(h.rows) == 0 {
			return errkind.ErrUnavailable.Errorf("part of the chat's history is missing")
		}
		out = h
		return nil
	})
	return out, err
}

// recordedBy names the agent that made a call: a chat's first agent leaves
// its own unnamed, and a fork can belong to another.
func recordedBy(kind agent.Kind, tool string) (json.RawMessage, error) {
	var call RecordedTool
	if err := json.Unmarshal([]byte(tool), &call); err != nil {
		return nil, err
	}
	if call.Source != "" {
		return json.RawMessage(tool), nil
	}
	call.Source = kind
	return json.Marshal(call)
}

// SameStart refuses a copied session whose first n events aren't its
// original's. Ids can differ: an agent may give its copy new ones.
func SameStart(original, copied []agent.Event, n int) error {
	if n > len(original) || n > len(copied) {
		return ErrBoundary
	}
	for i := range n {
		if original[i].Kind != copied[i].Kind || original[i].Text != copied[i].Text {
			return ErrBoundary
		}
	}
	return nil
}

// SaveFork records that a copied session is a chat with h before it. Call it
// before anything can list the copy as a chat of its own. original is the
// session it was copied from: the copy has to open with the same events.
func (s *Store) SaveFork(copied Entry, original []agent.Event, h *EarlierHistory) error {
	id := chatID(string(copied.Meta.Agent), copied.Meta.ID)
	if err := SameStart(original, copied.Events, h.skip); err != nil {
		return err
	}
	data, err := json.Marshal(forkFile{forkFileVersion, h.fromChat, id, copied.Meta.Cwd, h.rows})
	if err != nil {
		return err
	}
	if err := apphome.WriteFile(s.forkPath(id), data, 0o600); err != nil {
		return fmt.Errorf("store: save a fork's history: %w", err)
	}
	assigned, err := s.saveForkRoot(id, h, chainOf(eventRows(copied.Events), h.skip))
	if err != nil {
		return errors.Join(fmt.Errorf("store: save fork: %w", err), os.Remove(s.forkPath(id)))
	}
	s.routeMu.Lock()
	s.noteFork(id, assigned)
	s.routeMu.Unlock()
	return nil
}

// placeholder starts the session id of a fork that no agent's session starts.
// The chat goes on from its first handoff, as from an agent that said nothing.
const placeholder = "fork-"

// Placeholder reports whether r stands for no session of any agent.
func (r ChatSession) Placeholder() bool { return r.Session.placeholder() }

func (id ChatID) placeholder() bool { return strings.HasPrefix(id.SessionID(), placeholder) }

// OwnsTitle reports whether RepoGo keeps id's title, as no one agent's file
// can: the chat was handed off, or no agent has started it yet.
func (s *Store) OwnsTitle(id ChatID) bool { return id.placeholder() || s.JoinedSource(id) }

// StartFork makes a chat that shows h and waits for its first message.
// like is the chat it was forked from, as its row should read.
func (s *Store) StartFork(h *EarlierHistory, like session.Meta, fork ForkEvent, p ForkPoint, at time.Time) (ChatID, error) {
	like.ID, like.UpdatedAt, like.SizeBytes = placeholder+ids.New(), at, 0
	entry := Entry{Meta: like}
	id := chatID(string(like.Agent), like.ID)
	if err := s.SaveFork(entry, nil, h); err != nil {
		return "", err
	}
	err := s.RecordFork(id, fork, like.Settings, p, at)
	if err == nil {
		err = s.SyncBatch([]Entry{entry})
	}
	if err == nil {
		err = s.SetTitle(id, like.Title)
	}
	if err != nil {
		return "", errors.Join(err, s.dropUnstarted(id))
	}
	return id, nil
}

// listPlaceholders puts back the forks still waiting for a first message that
// a rebuilt cache lacks: no sweep finds them, as they have no session.
func (s *Store) listPlaceholders() error {
	for id, assigned := range maps.Clone(s.forks.chats) {
		if !id.placeholder() || s.JoinedSource(id) {
			continue
		}
		if _, err := s.Info(id); !errors.Is(err, ErrNotFound) {
			if err != nil {
				return err
			}
			continue
		}
		if err := s.listPlaceholder(id, assigned); err != nil {
			return fmt.Errorf("store: list fork %s: %w", assigned, err)
		}
	}
	return nil
}

func (s *Store) listPlaceholder(id, assigned ChatID) error {
	ranges, err := s.ChatSessions(assigned)
	if err != nil {
		return err
	}
	h := s.before(ranges[0])
	info, err := os.Stat(s.forkPath(id))
	if err != nil || h == nil || len(h.rows) == 0 {
		// Its file was all there was of it.
		return s.dropUnstarted(id)
	}
	title, err := keptTitle(s.db, id)
	if err != nil {
		return err
	}
	return s.SyncBatch([]Entry{{Meta: session.Meta{Agent: id.Kind(), ID: id.SessionID(), Cwd: h.cwd, Title: title, UpdatedAt: info.ModTime()}}})
}

func (s *Store) forkPath(id ChatID) string {
	return filepath.Join(s.forks.dir, string(id.Kind())+"-"+filepath.Base(id.SessionID())+".json")
}

// Called during startup or with routeMu held.
func (s *Store) noteFork(id, assigned ChatID) {
	if s.forks.chats == nil {
		s.forks.chats = make(map[ChatID]ChatID)
	}
	s.forks.chats[id] = assigned
}

func (s *Store) forkedChat(id ChatID) (assigned ChatID, ok bool) {
	s.routeMu.RLock()
	defer s.routeMu.RUnlock()
	assigned, ok = s.forks.chats[id]
	return assigned, ok
}

func (s *Store) loadForks(q querier) error {
	rows, err := q.Query(`SELECT chat_id, agent, session_id FROM state.chat_sessions WHERE before_agents IS NOT NULL`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id ChatID
		var kind, sessionID string
		if err := rows.Scan(&id, &kind, &sessionID); err != nil {
			return err
		}
		s.noteFork(chatID(kind, sessionID), id)
	}
	return rows.Err()
}

// dropFork forgets a deleted fork, whose rows are already gone.
func (s *Store) dropFork(id ChatID) {
	s.routeMu.Lock()
	_, ok := s.forks.chats[id]
	delete(s.forks.chats, id)
	s.routeMu.Unlock()
	if ok {
		s.forks.last.Store(nil)
		_ = os.Remove(s.forkPath(id))
	}
}

// savedHistory is a fork file read for the sync.
type savedHistory struct {
	session ChatID
	cwd     string
	rows    []row
	// events has no tool calls: only a handoff reads them, off rows.
	events []agent.Event
}

// end is when the fork's own agent took over from the last one in h, or 0 for
// a chat with nothing before its first range.
func (h *savedHistory) end() int64 {
	if h == nil {
		return 0
	}
	for i := len(h.events) - 1; i >= 0; i-- {
		if isSwitch(h.events[i]) {
			return h.events[i].At
		}
	}
	return 0
}

// before is the history r's fork file holds: nil when the chat has none, and
// without rows when the file is gone or can't be trusted.
func (s *Store) before(r ChatSession) *savedHistory {
	if !r.Forked {
		return nil
	}
	if last := s.forks.last.Load(); last != nil && last.session == r.Session {
		return last
	}
	h, err := readForkFile(s.forkPath(r.Session), r)
	if err != nil {
		return &savedHistory{session: r.Session}
	}
	s.forks.last.Store(h)
	return h
}

func readForkFile(path string, r ChatSession) (*savedHistory, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f forkFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, err
	}
	h := &savedHistory{session: r.Session, cwd: f.Cwd, rows: make([]row, len(f.Events)), events: make([]agent.Event, len(f.Events))}
	dividers := 0
	for i, e := range f.Events {
		h.events[i] = agent.Event{Kind: agent.EventKind(e.Kind), TurnID: e.Turn, Text: e.Text, At: e.At}
		h.rows[i] = unchainedRows(h.events[i : i+1])[0]
		if len(e.Tool) > 0 {
			h.rows[i].tool = string(e.Tool)
		}
		if isSwitch(h.events[i]) {
			dividers++
		}
	}
	if f.Version != forkFileVersion || f.Session != r.Session || dividers != len(r.Before) || len(h.rows) == 0 {
		return nil, ErrBoundary
	}
	return h, nil
}

func isSwitch(e agent.Event) bool {
	var ev ChatEvent
	return e.Kind == agent.EventChatEvent && json.Unmarshal([]byte(e.Text), &ev) == nil && ev.Type == ChatEventSwitch
}

// ForkedVisits is each agent's visit from before the chat was forked, for a
// handoff to read: root's Before, then its own agent's if the file has any of
// it. Empty for a chat that isn't such a fork.
func (s *Store) ForkedVisits(root ChatSession) ([][]agent.Event, error) {
	h := s.before(root)
	if h == nil {
		return nil, nil
	}
	if len(h.rows) == 0 {
		return nil, ErrBoundary
	}
	out := make([][]agent.Event, 0, len(root.Before))
	var visit []agent.Event
	for i, e := range h.events {
		if isSwitch(e) {
			out, visit = append(out, visit), nil
			continue
		}
		if tool, ok := h.rows[i].tool.(string); ok {
			e.Tool = &agent.ToolCall{}
			if err := json.Unmarshal([]byte(tool), e.Tool); err != nil {
				return nil, err
			}
		}
		visit = append(visit, e)
	}
	if len(visit) > 0 {
		out = append(out, visit)
	}
	return out, nil
}

// forkHistory is a fork's whole chat: its file, then what e added to it.
// nil means the chat has since been handed off, and a joined sync writes it.
func (b *batch) forkHistory(id ChatID, e Entry) (*history, error) {
	ranges, err := chatSessions(b.tx, id)
	if err != nil || len(ranges) != 1 {
		return nil, err
	}
	root := ranges[0]
	h, err := assemble(ranges, map[ChatID]Entry{root.Session: e}, b.s.before(root), true)
	if err != nil {
		return nil, err
	}
	if err := b.saveBounds(id, []ChatSession{root}, ranges); err != nil {
		return nil, err
	}
	if h.missing {
		if err := h.cachedPrefix(b.tx, root.Session); err != nil {
			return nil, err
		}
	}
	h.entry.Meta = e.Meta
	h.startedAt = root.StartedAt
	return &h, h.checkIDs()
}

// missingBefore stands in for a fork file that can't be read.
func (h *history) missingBefore(root ChatSession) {
	h.missing = true
	h.marker(root, ChatEventMissing, root.Session.Kind())
}
