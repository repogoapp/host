package store

import (
	"errors"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/sqlitedb"
)

func assignedID(t *testing.T, db *Store, alias ChatID) ChatID {
	t.Helper()
	id, err := db.ResolveChatID(alias)
	if err != nil || !generatedIDFormat.MatchString(string(id)) {
		t.Fatalf("resolve %q: %q, %v", alias, id, err)
	}
	if got, err := db.ResolveChatID(id); err != nil || got != id {
		t.Fatalf("resolve %q: %q, %v", id, got, err)
	}
	if current, err := db.CurrentSession(id); err != nil || current != alias {
		t.Fatalf("current session of %q: %q, %v, want %q", id, current, err, alias)
	}
	return id
}

func checkChatCounts(t *testing.T, db *Store, want int) {
	t.Helper()
	var chats, sessions int
	err := db.db.QueryRow(`SELECT count(*) FILTER (WHERE position = 0), count(*) FROM state.chat_sessions`).Scan(&chats, &sessions)
	if err != nil || chats != want || sessions != want {
		t.Fatalf("got %d chats, %d sessions, %v, want %d each", chats, sessions, err, want)
	}
}

func TestChatIDAssignedBeforeFirstNotification(t *testing.T) {
	db := newStore(t)
	ids := map[ChatID]ChatID{}
	db.Notify(func(c Change) {
		for _, alias := range c.Changed {
			id := assignedID(t, db, alias)
			if prior, ok := ids[alias]; ok && prior != id {
				t.Fatalf("id changed for %q: %q to %q", alias, prior, id)
			}
			ids[alias] = id
		}
	})
	at := time.UnixMilli(100)
	if err := db.SetStatus("claude:same", "/tmp/p", agent.ChatWorking, at, TurnObservation{}); err != nil {
		t.Fatal(err)
	}
	first := ids["claude:same"]
	if first == "" {
		t.Fatal("missing identity before the transcript")
	}
	a := Entry{Meta: session.Meta{Agent: agent.KindClaude, ID: "same", UpdatedAt: at}}
	b := Entry{Meta: session.Meta{Agent: agent.KindCodex, ID: "same", UpdatedAt: at}}
	for range 2 {
		if err := db.SyncBatch([]Entry{a, b, b}); err != nil {
			t.Fatal(err)
		}
	}
	if other := ids["codex:same"]; other == "" || other == first {
		t.Fatalf("wrong assignments: %v", ids)
	}
	checkChatCounts(t, db, 2)
	for alias := range ids {
		page, chat, _, err := db.Open(alias, nil, 40)
		if err != nil || page.ChatID != alias || chat.ID != alias {
			t.Fatalf("wire id for %q: page %q, chat %q, %v", alias, page.ChatID, chat.ID, err)
		}
	}
}

func TestChatIDBackfillAndCacheRebuild(t *testing.T) {
	dir := t.TempDir()
	open := func() *Store {
		db, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	db := open()
	write(t, db, "warm", 100, 2)
	if err := db.SetChatPinned("claude:warm", true, time.UnixMilli(200)); err != nil {
		t.Fatal(err)
	}
	before, err := db.Info("claude:warm")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a cache created by a host without assigned ids.
	if _, err := db.db.Exec(`DROP TABLE state.chat_sessions`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db = open()
	id := assignedID(t, db, "claude:warm")
	var started, start, chain int64
	err = db.db.QueryRow(`SELECT started_at, start_idx, start_chain FROM state.chat_sessions
		WHERE chat_id = ? AND position = 0 AND end_idx IS NULL AND end_chain IS NULL`, id).
		Scan(&started, &start, &chain)
	if err != nil || started != 100 || start != 0 || chain != emptyChain {
		t.Fatalf("initial range: %d %d %d, %v", started, start, chain, err)
	}
	after, err := db.Info("claude:warm")
	if err != nil || after.Revision != before.Revision || after.VoiceNumber != before.VoiceNumber || after.PinnedAt == nil {
		t.Fatalf("backfill changed the chat: %+v, %v", after, err)
	}
	db.Close()
	db = open()
	if got := assignedID(t, db, "claude:warm"); got != id {
		t.Fatal("reopen changed id")
	}
	db = rebuildCache(t, db, dir)
	write(t, db, "warm", 300, 3)
	if got := assignedID(t, db, "claude:warm"); got != id {
		t.Fatal("reimport changed id")
	}
	checkChatCounts(t, db, 1)
}

func TestChatIDConcurrentDiscovery(t *testing.T) {
	db := newStore(t)
	at := time.UnixMilli(120)
	start := make(chan struct{})
	done := make(chan error, 2)
	go func() {
		<-start
		done <- db.Sync(session.Meta{Agent: agent.KindClaude, ID: "live", UpdatedAt: at}, nil)
	}()
	go func() {
		<-start
		done <- db.SetStatus("claude:live", "/tmp/p", agent.ChatWorking, at, TurnObservation{})
	}()
	close(start)
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	assignedID(t, db, "claude:live")
	checkChatCounts(t, db, 1)
}

func TestChatIDOnlyRetiredOnExplicitDelete(t *testing.T) {
	db := newStore(t)
	write(t, db, "a", 100, 1)
	id := assignedID(t, db, "claude:a")
	if n, err := db.Prune(nil); n != 1 || err != nil {
		t.Fatalf("prune: %d, %v", n, err)
	}
	write(t, db, "a", 200, 2)
	if got := assignedID(t, db, "claude:a"); got != id {
		t.Fatal("missing file lost its identity")
	}
	if err := db.Delete("claude:a"); err != nil {
		t.Fatal(err)
	}
	for _, missing := range []ChatID{"claude:a", id} {
		if _, err := db.ResolveChatID(missing); !errors.Is(err, ErrNotFound) {
			t.Fatalf("lookup after delete %q: %v", missing, err)
		}
	}
	checkChatCounts(t, db, 0)
}

func TestChatIDFailureRollsBackImport(t *testing.T) {
	db := newStore(t)
	heard := listen(db)
	if _, err := db.db.Exec(`CREATE TRIGGER state.reject_session BEFORE INSERT ON chat_sessions
		BEGIN SELECT RAISE(ABORT, 'write failed'); END`); err != nil {
		t.Fatal(err)
	}
	if err := db.Sync(session.Meta{Agent: agent.KindClaude, ID: "a", UpdatedAt: time.UnixMilli(100)}, nil); err == nil {
		t.Fatal("import accepted a missing mapping")
	}
	checkChatCounts(t, db, 0)
	if _, err := db.Info("claude:a"); !errors.Is(err, ErrNotFound) || len(heard()) != 0 {
		t.Fatalf("failed import published a chat: %v", err)
	}
}

func TestChatAliasStaysAtTheFirstRange(t *testing.T) {
	db := newStore(t)
	const alias = "claude:original"
	write(t, db, "original", 100, 2)
	id := assignedID(t, db, alias)
	if _, err := db.db.Exec(`UPDATE state.chat_sessions SET end_idx=2, end_chain=42 WHERE chat_id=?`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CurrentSession(alias); !errors.Is(err, ErrNotFound) {
		t.Fatalf("closed session was writable: %v", err)
	}
	if _, err := db.db.Exec(`INSERT INTO state.chat_sessions
		(chat_id,position,agent,session_id,started_at,start_idx,start_chain)
		VALUES (?,1,?,?,200,0,?)`, id, agent.KindCodex, "second", emptyChain); err != nil {
		t.Fatal(err)
	}
	for _, key := range []ChatID{alias, id} {
		if got, err := db.ChatAlias(key); err != nil || got != alias {
			t.Fatalf("alias of %q = %q, %v", key, got, err)
		}
		if got, err := db.CurrentSession(key); err != nil || got != "codex:second" {
			t.Fatalf("current of %q = %q, %v", key, got, err)
		}
	}
	ranges, err := db.ChatSessions(id)
	if err != nil || len(ranges) != 2 {
		t.Fatalf("ranges: %+v, %v", ranges, err)
	}
	first, last := ranges[0], ranges[1]
	if first.Session != alias || first.EndIndex == nil || *first.EndIndex != 2 || first.EndChain == nil || *first.EndChain != 42 ||
		last.Session != "codex:second" || last.Position != 1 || last.StartedAt != 200 || last.StartChain != emptyChain || last.EndIndex != nil || last.EndChain != nil {
		t.Fatalf("ranges: %+v", ranges)
	}
}

func TestAssignedIDAndNativeSessionWithSameValue(t *testing.T) {
	db := newStore(t)
	write(t, db, "first", 100, 1)
	id := assignedID(t, db, "claude:first")
	write(t, db, string(id), 200, 1)
	native := ChatID("claude:" + string(id))
	if other := assignedID(t, db, native); other == id {
		t.Fatal("session suffix took over the first chat")
	}
	for key, want := range map[ChatID]ChatID{id: "claude:first", native: native} {
		if got, err := db.ChatAlias(key); err != nil || got != want {
			t.Fatalf("alias of %q = %q, %v, want %q", key, got, err, want)
		}
	}
}

func TestChatIDRootOwnsIdentity(t *testing.T) {
	db := newStore(t)
	var tables int
	if err := db.db.QueryRow(`SELECT count(*) FROM state.sqlite_master WHERE type='table' AND name='chats'`).Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("unexpected identity table: %d, %v", tables, err)
	}
	id, _ := switched(t, db)
	// The original session is closed, so the open-owner index cannot protect it.
	if _, err := db.db.Exec(`INSERT INTO state.chat_sessions
		(chat_id, position, agent, session_id, started_at, start_idx, start_chain)
		VALUES ('rg_other', 0, ?, ?, 100, 0, ?)`, original.Kind(), original.SessionID(), emptyChain); err == nil {
		t.Fatal("two chats rooted in the same session")
	}
	for _, key := range []ChatID{original, second, id} {
		if got, err := db.ResolveChatID(key); err != nil || got != id {
			t.Fatalf("resolve %q: %q, %v", key, got, err)
		}
	}
}

func TestChatIDReopenWithSeparateIdentityTable(t *testing.T) {
	dir := t.TempDir()
	raw := sqlitedb.Open(filepath.Join(dir, StateFile))
	defer raw.Close()
	if _, err := raw.Exec(`CREATE TABLE chats (id TEXT PRIMARY KEY NOT NULL, created_at INTEGER NOT NULL) WITHOUT ROWID;
		INSERT INTO chats VALUES ('rg_saved', 100), ('rg_stale', 200);
		CREATE TABLE chat_sessions (
			chat_id TEXT NOT NULL REFERENCES chats(id), position INTEGER NOT NULL, agent TEXT NOT NULL,
			session_id TEXT NOT NULL, started_at INTEGER NOT NULL, start_idx INTEGER NOT NULL, start_chain INTEGER NOT NULL,
			end_idx INTEGER, end_chain INTEGER, end_size INTEGER, end_mtime INTEGER,
			PRIMARY KEY(chat_id, position)
		) WITHOUT ROWID;
		INSERT INTO chat_sessions VALUES ('rg_saved', 0, 'claude', 'abc', 100, 0, 1, 2, 3, 4, 5),
			('rg_saved', 1, 'codex', 'xyz', 200, 0, 1, NULL, NULL, NULL, NULL)`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if !slices.Contains(db.Kept(), "chats") {
		t.Fatal("unexpected removal of existing table")
	}
	if _, err := db.ResolveChatID("rg_stale"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("accepted id without a root: %v", err)
	}
	if got, err := db.ResolveChatID(original); err != nil || got != "rg_saved" {
		t.Fatal(got, err)
	}
	if ranges, err := db.ChatSessions("rg_saved"); err != nil || len(ranges) != 2 || ranges[1].FromModel != nil || ranges[1].ToModel != nil {
		t.Fatalf("legacy ranges: %+v %v", ranges, err)
	}
	if current, err := db.CurrentSession("rg_saved"); err != nil || current != second {
		t.Fatal(current, err)
	}
	write(t, db, "new", 300, 1)
	assignedID(t, db, "claude:new")
	var count int
	if err := db.db.QueryRow("SELECT count(*) FROM state.chats").Scan(&count); err != nil || count != 2 {
		t.Fatalf("unused table changed: %d, %v", count, err)
	}
}

func TestChatIDDeleteClearsAllRangesAndRoutes(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, _ := threeRanges(t, db)
	write(t, db, "other", 500, 1)
	other := assignedID(t, db, "claude:other")
	if err := db.Delete(original); err != nil {
		t.Fatal(err)
	}
	check := func(db *Store) {
		t.Helper()
		checkChatCounts(t, db, 1)
		if got := assignedID(t, db, "claude:other"); got != other {
			t.Fatal(got)
		}
		for _, key := range []ChatID{original, second, id} {
			if _, err := db.ResolveChatID(key); !errors.Is(err, ErrNotFound) || db.JoinedSource(key) || db.HookAlias(key) != key {
				t.Fatalf("deleted chat still routed through %q: %v", key, err)
			}
		}
	}
	check(db)
	db.Close()
	db, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	check(db)
}
