package chatsync

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
)

type sourceStamp struct {
	id      store.ChatID
	present bool
	mtime   int64
	size    int64
}

// Partition before the ordinary import so no constituent appears as a
// separate chat. A failure in one conversation leaves the others available.
func (s *Syncer) syncJoined(ctx context.Context, metas *[]session.Meta, stats *syncStats) error {
	chats, err := s.db.JoinedChats()
	if err != nil || len(chats) == 0 {
		return err
	}
	sources := map[store.ChatID]session.Meta{}
	for _, ids := range chats {
		for _, id := range ids {
			sources[id] = session.Meta{}
		}
	}
	ordinary := (*metas)[:0]
	for _, m := range *metas {
		id := store.ChatID(agent.ChatID(m.Agent, m.ID))
		if _, ok := sources[id]; ok {
			sources[id] = m
		} else {
			ordinary = append(ordinary, m)
		}
	}
	*metas = ordinary
	if s.joined == nil {
		s.joined = map[store.ChatID][]sourceStamp{}
	}
	for chat, ids := range chats {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		stamps := make([]sourceStamp, len(ids))
		for i, id := range ids {
			m := sources[id]
			stamps[i] = sourceStamp{id, m.ID != "", m.UpdatedAt.UnixNano(), m.SizeBytes}
		}
		if slices.Equal(s.joined[chat], stamps) {
			continue
		}
		if err := s.importJoined(ctx, chat, ids, sources, stats); err != nil {
			s.log.Warn("chatsync: could not import joined history", "chat", chat, "err", err)
			stats.errors++
			continue
		}
		s.joined[chat] = stamps
		stats.synced++
	}
	return nil
}

func (s *Syncer) importJoined(ctx context.Context, chat store.ChatID, ids []store.ChatID, metas map[store.ChatID]session.Meta, stats *syncStats) error {
	entries := make(map[store.ChatID]store.Entry, len(ids))
	for _, id := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		m := metas[id]
		if _, ok := entries[id]; ok || m.ID == "" {
			continue
		}
		start := time.Now()
		events, err := s.sessions.Events(m)
		stats.parse += time.Since(start)
		if err != nil {
			return err
		}
		stats.events += len(events)
		entries[id] = store.Entry{Meta: m, Events: events, At: s.sessions.At(m)}
	}
	start := time.Now()
	err := s.db.SyncJoined(chat, len(ids)-1, entries)
	stats.write += time.Since(start)
	return err
}

// SwitchSources reads each native file once. The commit checks its visible
// rows against the cached history before it can close the outgoing range.
func (s *Syncer) SwitchSources(ctx context.Context, ranges []store.ChatSession, cwd string) (map[store.ChatID]store.Entry, error) {
	src := make(map[store.ChatID]store.Entry, len(ranges)+1)
	for _, r := range ranges {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, ok := src[r.Session]; ok {
			continue
		}
		m, _, err := s.sessions.Find(r.Session.Kind(), r.Session.SessionID())
		absent := false
		if errors.Is(err, session.ErrNotFound) && r.EndIndex == nil && ctx.Err() == nil {
			m, err = s.sessions.Lookup(r.Session.Kind(), r.Session.SessionID())
			if errors.Is(err, session.ErrNotFound) && (r.Position > 0 || r.Placeholder()) && r.StartIndex == 0 {
				// The cut still has to match the entire cached prefix at commit.
				m = session.Meta{Agent: r.Session.Kind(), ID: r.Session.SessionID(), Cwd: cwd, UpdatedAt: time.UnixMilli(r.StartedAt)}
				absent, err = true, nil
			}
		}
		if errors.Is(err, session.ErrNotFound) && r.EmptyRange() {
			continue
		}
		if err != nil {
			return nil, err
		}
		// Only the bytes m counted: the cut saves both, and a line written
		// since would leave a size that can't read the events back.
		at := s.sessions.At(m)
		var events []agent.Event
		if !absent {
			if events, err = at(m.SizeBytes); err != nil {
				return nil, err
			}
			// The size is one total: had an earlier file grown, its bytes
			// would have been read in place of a later one's.
			if len(m.Files()) > 1 {
				if err := s.CheckResume(r.Session, m); err != nil {
					return nil, err
				}
			}
		}
		src[r.Session] = store.Entry{Meta: m, Events: events, At: at}
	}
	return src, nil
}

// SaveFork records the history copied lacks, before a sweep can list it as a
// chat of its own. Hold discovery from before the copy is made until then.
func (s *Syncer) SaveFork(from, copied store.ChatID, h *store.EarlierHistory) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, original, err := s.sessions.Read(from.Kind(), from.SessionID())
	if err != nil {
		return err
	}
	e, err := s.readCopy(copied)
	if err != nil {
		return err
	}
	return s.db.SaveFork(e, original, h)
}

// readCopy looks for a session just made, which the last listing can predate.
func (s *Syncer) readCopy(id store.ChatID) (store.Entry, error) {
	m, err := s.sessions.Lookup(id.Kind(), id.SessionID())
	if err != nil {
		return store.Entry{}, err
	}
	events, err := s.sessions.Events(m)
	return store.Entry{Meta: m, Events: events}, err
}

// ImportCopy lists a copied session as a chat now. A sweep would pass over it
// while another chat's session opens in the same folder.
func (s *Syncer) ImportCopy(id store.ChatID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, err := s.readCopy(id)
	if err != nil {
		return err
	}
	if err := s.db.SyncBatch([]store.Entry{e}); err != nil {
		return err
	}
	// Fail-soft: the next sweep reads its subagents again.
	_, _ = s.syncChildren(e.Meta)
	return nil
}

// CheckCopy confirms that a copied session opens with everything its original has.
func (s *Syncer) CheckCopy(copied store.ChatID, original store.Entry) error {
	e, err := s.readCopy(copied)
	if err != nil {
		return err
	}
	return store.SameStart(original.Events, e.Events, len(original.Events))
}

// CheckCut confirms that a copied session is the first n events of its original.
func (s *Syncer) CheckCut(from, copied store.ChatID, n int) error {
	_, original, err := s.sessions.Read(from.Kind(), from.SessionID())
	if err != nil {
		return err
	}
	e, err := s.readCopy(copied)
	if err != nil {
		return err
	}
	if len(e.Events) != n {
		return store.ErrBoundary
	}
	return store.SameStart(original, e.Events, n)
}

func (s *Syncer) MissingHead(native store.ChatID) (bool, error) {
	_, err := s.sessions.Lookup(native.Kind(), native.SessionID())
	if errors.Is(err, session.ErrNotFound) {
		return true, nil
	}
	return false, err
}

type openingKey struct {
	kind agent.Kind
	cwd  string
}

// A thread may appear in a listing between thread creation and receipt of
// its id. Defer discovery of new files for just that provider and folder.
// The next sweep resolves them against the committed ranges.
func (s *Syncer) HoldDiscovery(kind agent.Kind, cwd string) func() {
	key := openingKey{kind, cwd}
	s.openingMu.Lock()
	if s.opening == nil {
		s.opening = make(map[openingKey]int)
	}
	s.opening[key]++
	s.openingMu.Unlock()
	return func() {
		s.openingMu.Lock()
		s.opening[key]--
		if s.opening[key] == 0 {
			delete(s.opening, key)
		}
		s.openingMu.Unlock()
		s.Refresh("")
	}
}

func (s *Syncer) openingSession(m session.Meta) bool {
	s.openingMu.Lock()
	defer s.openingMu.Unlock()
	return s.opening[openingKey{m.Agent, m.Cwd}] > 0
}

// Recheck after opening a provider process. A file can change while the
// thread is loaded, before the host has sent any prompt.
func (s *Syncer) CheckResume(id store.ChatID, before session.Meta) error {
	current, _, err := s.sessions.Find(id.Kind(), id.SessionID())
	if err != nil {
		return err
	}
	if !before.SameFiles(current) {
		return store.ErrBoundary
	}
	return nil
}

// DeleteJoined serializes with discovery so a sweep cannot reimport files
// from a listing made just before the ranges disappear.
func (s *Syncer) DeleteJoined(alias store.ChatID, cwd string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := s.db.ResolveChatID(alias)
	if err != nil {
		return err
	}
	ranges, err := s.db.ChatSessions(id)
	if err != nil {
		return err
	}
	if len(ranges) < 2 || ranges[0].Session != alias {
		return store.ErrBoundary
	}
	// Only the most recent visit owns the end of a reused file.
	seen := map[store.ChatID]bool{}
	var doomed []session.Meta
	for i := len(ranges) - 1; i >= 0; i-- {
		r := ranges[i]
		if seen[r.Session] {
			continue
		}
		seen[r.Session] = true
		m, events, err := s.sessions.Read(r.Session.Kind(), r.Session.SessionID())
		if errors.Is(err, session.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if m.Cwd != cwd {
			continue
		}
		entry := store.Entry{Meta: m, Events: events, At: s.sessions.At(m)}
		if r.EndIndex == nil {
			ok, err := s.db.HeadUnchanged(ranges, entry)
			if err != nil {
				return err
			}
			if !ok {
				continue
			}
		} else if !r.Unchanged(entry) {
			continue
		}
		if err := s.sessions.CheckDelete(m); err != nil {
			return err
		}
		doomed = append(doomed, m)
	}
	// Nothing goes until every session may, so a refusal leaves the chat whole.
	for _, m := range doomed {
		if err := s.sessions.DeleteUnchanged(m); err != nil && !errors.Is(err, session.ErrNotFound) {
			return err
		}
	}
	if err := s.db.Delete(alias); err != nil {
		return err
	}
	delete(s.joined, id)
	return nil
}
