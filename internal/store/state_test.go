package store

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/sqlitedb"
)

// rebuildCache closes db, marks its cache as another schema's and reopens the
// directory, which deletes and rebuilds the cache as a schema change does.
func rebuildCache(t *testing.T, db *Store, dir string) *Store {
	t.Helper()
	db.Close()
	raw := sqlitedb.Open(filepath.Join(dir, CacheFile))
	if _, err := raw.Exec(`PRAGMA user_version = 7`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	reopened, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	t.Cleanup(func() { reopened.Close() })
	return reopened
}

// What the user made lives in state.db, so a cache rebuild (any schema
// change) keeps resolves, pins, voice numbers, picks and queued turns.
func TestStateSurvivesACacheRebuild(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	write(t, db, "a", 1000, 1)
	if err := db.SetResolved("claude:a", true, time.UnixMilli(2000)); err != nil {
		t.Fatal(err)
	}
	if err := db.SetChatPinned("claude:a", true, time.UnixMilli(2500)); err != nil {
		t.Fatal(err)
	}
	if err := db.Pick("/tmp/picked", time.UnixMilli(3000)); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveQueue("claude:a", []agent.StoredTurn{{TurnID: "t1", QueuedAt: time.UnixMilli(4000),
		Request: agent.TurnRequest{ChatID: "claude:a", Agent: agent.KindClaude, Prompt: "next"}}}); err != nil {
		t.Fatal(err)
	}
	id := assignedID(t, db, "claude:a")
	if _, err := db.AddReminder(Reminder{Text: "follow up", DueAt: 5000, ChatID: "claude:a", SetBy: "user", CreatedAt: 3000}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetChatParent("claude:child", "claude:a"); err != nil {
		t.Fatal(err)
	}
	before, err := db.Info("claude:a")
	if err != nil || before.VoiceNumber == 0 {
		t.Fatalf("no voice number before the rebuild: %+v, %v", before, err)
	}

	db = rebuildCache(t, db, dir)
	if _, err := db.Info("claude:a"); err == nil {
		t.Fatal("the cache was not rebuilt")
	}
	write(t, db, "a", 1000, 1)
	alias, err := db.ChatAlias(id)
	if err != nil || alias != "claude:a" || assignedID(t, db, alias) != id {
		t.Fatalf("lost chat: %q, %v", alias, err)
	}
	if rows, err := db.Reminders(); err != nil || len(rows) != 1 || rows[0].ChatID != string(alias) {
		t.Fatalf("reminder: %+v, %v", rows, err)
	}
	if queues, err := db.LoadQueues(); err != nil || len(queues[string(alias)]) != 1 || queues[string(alias)][0].Request.ChatID != string(alias) {
		t.Fatalf("pending send: %+v, %v", queues, err)
	}
	after, err := db.Info(alias)
	if err != nil {
		t.Fatal(err)
	}
	if after.ResolvedAt == nil || *after.ResolvedAt != 2000 {
		t.Errorf("resolve lost: %v", after.ResolvedAt)
	}
	if after.PinnedAt == nil || *after.PinnedAt != 2500 {
		t.Errorf("pin lost: %v", after.PinnedAt)
	}
	if after.VoiceNumber != before.VoiceNumber {
		t.Errorf("voice number changed: %d, was %d", after.VoiceNumber, before.VoiceNumber)
	}
	if after.QueuedCount != 1 || after.QueueRevision != 1 {
		t.Errorf("queue on the row = %d at %d, want 1 at 1", after.QueuedCount, after.QueueRevision)
	}
	if roots, _ := db.Roots(); !slices.Contains(roots, "/tmp/picked") {
		t.Errorf("pick lost: roots = %v", roots)
	}
	// Search is the cache's own, rebuilt with it.
	if page, err := db.Chats(ChatQuery{Search: "chat"}); err != nil || len(page.Chats) != 1 {
		t.Errorf("search after the rebuild = %+v, %v", page.Chats, err)
	}
	write(t, db, "child", 1100, 1)
	if child, err := db.Info("claude:child"); err != nil || child.ParentID != alias {
		t.Fatalf("child: %+v, %v", child, err)
	}
}

// After a rebuild, chats come back a few at a time. One deleted meanwhile
// takes only its own state; a chat not yet re-imported keeps its resolve and
// its voice number, which a new chat cannot take.
func TestAPartialRebuildKeepsStateOfChatsNotYetImported(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i, id := range []string{"kept", "deleted", "later"} {
		write(t, db, id, int64(1000+i), 1)
		if err := db.SetResolved(ChatID("claude:"+id), true, time.UnixMilli(5000)); err != nil {
			t.Fatal(err)
		}
	}
	later, _ := db.Info("claude:later")

	db = rebuildCache(t, db, dir)
	write(t, db, "kept", 1000, 1)
	write(t, db, "deleted", 1001, 1)
	if err := db.Delete("claude:deleted"); err != nil {
		t.Fatal(err)
	}
	// A new chat is numbered while "later" is still missing from the cache.
	write(t, db, "new", 9000, 1)
	fresh, _ := db.Info("claude:new")
	if fresh.VoiceNumber == 0 || fresh.VoiceNumber == later.VoiceNumber {
		t.Fatalf("new chat's voice number = %d, must not be the absent chat's %d", fresh.VoiceNumber, later.VoiceNumber)
	}

	write(t, db, "later", 1002, 1)
	back, err := db.Info("claude:later")
	if err != nil {
		t.Fatal(err)
	}
	if back.ResolvedAt == nil || back.VoiceNumber != later.VoiceNumber {
		t.Fatalf("a chat imported late lost its state: %+v", back)
	}
	write(t, db, "deleted", 1001, 1)
	if gone, _ := db.Info("claude:deleted"); gone.ResolvedAt != nil {
		t.Fatal("a deleted chat's resolve came back with it")
	}
}

// Resolving then unresolving leaves no row, and a conditional unresolve
// writes nothing when its condition fails.
func TestChatMarksWriteOnlyWhatChanged(t *testing.T) {
	db := newStore(t)
	write(t, db, "a", 1000, 1)
	var told int
	db.Notify(func(Change) { told++ })

	if err := db.SetResolved("claude:a", true, time.UnixMilli(5000)); err != nil {
		t.Fatal(err)
	}
	if cleared, err := db.UnresolveIfActive("claude:a", time.UnixMilli(4000)); err != nil || cleared {
		t.Fatalf("a prompt older than the resolve cleared it: %v, %v", cleared, err)
	}
	if told != 1 {
		t.Fatalf("told %d changes, want 1: a change that wrote nothing is not news", told)
	}
	if cleared, err := db.UnresolveIfActive("claude:a", time.UnixMilli(6000)); err != nil || !cleared {
		t.Fatalf("a newer prompt did not clear the resolve: %v, %v", cleared, err)
	}
	var rows int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM state.chat_marks`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("chat_marks holds %d rows after clearing, want 0 (%v)", rows, err)
	}
}

// A prompt in the file clears a resolve but not a pin, so the import's
// cleanup must leave the row; unpinning then drops it.
func TestAPromptClearsAResolveButKeepsThePin(t *testing.T) {
	db := newStore(t)
	write(t, db, "a", 1000, 1)
	if err := db.SetResolved("claude:a", true, time.UnixMilli(2000)); err != nil {
		t.Fatal(err)
	}
	if err := db.SetChatPinned("claude:a", true, time.UnixMilli(2000)); err != nil {
		t.Fatal(err)
	}
	c := syncEvents(t, db, agent.KindClaude, "a", []agent.Event{
		{Kind: agent.EventUserMessage, Text: "again", At: 3000},
		{Kind: agent.EventTurnStarted, TurnID: "t1", At: 3000},
	})
	if c.ResolvedAt != nil {
		t.Fatalf("a newer prompt left the resolve: %d", *c.ResolvedAt)
	}
	if c.PinnedAt == nil || *c.PinnedAt != 2000 {
		t.Fatalf("the prompt took the pin: %v", c.PinnedAt)
	}

	if err := db.SetChatPinned("claude:a", false, time.UnixMilli(4000)); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM state.chat_marks`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("chat_marks holds %d rows after unpinning, want 0 (%v)", rows, err)
	}
}

// A project's marks are one row: clearing one leaves the others, and the row
// goes once nothing is set.
func TestProjectMarksKeepEachOther(t *testing.T) {
	db := newStore(t)
	if err := db.Pick("/tmp/p", time.UnixMilli(1000)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.updateProjectMarks("/tmp/p", func(m *ProjectMarks) bool {
		m.Name = ptr("Mine")
		return true
	}); err != nil {
		t.Fatal(err)
	}
	unpick := func(m *ProjectMarks) bool { m.PickedAt = nil; return true }
	if _, err := db.updateProjectMarks("/tmp/p", unpick); err != nil {
		t.Fatal(err)
	}
	var name string
	if err := db.db.QueryRow(`SELECT name FROM state.project_marks WHERE path = '/tmp/p'`).Scan(&name); err != nil || name != "Mine" {
		t.Fatalf("name after unpicking = %q, %v", name, err)
	}
	if _, err := db.updateProjectMarks("/tmp/p", func(m *ProjectMarks) bool { m.Name = nil; return true }); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM state.project_marks`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("project_marks holds %d rows with nothing set, want 0 (%v)", rows, err)
	}
}

// A chat's queue round-trips through state.db, its row carries the count and
// a version that moves on every save, the empty one included.
func TestSaveQueueFeedsTheRowAndChatsQueue(t *testing.T) {
	db := newStore(t)
	write(t, db, "a", 1000, 1)
	var changed []ChatID
	db.Notify(func(c Change) { changed = append(changed, c.Changed...) })

	shot := agent.Attachment{Name: "shot.png", MimeType: "image/png", Path: "/tmp/shot.png"}
	turns := []agent.StoredTurn{
		{TurnID: "t1", QueuedAt: time.UnixMilli(2000), Request: agent.TurnRequest{ChatID: "claude:a", Agent: agent.KindClaude,
			Prompt: "first", Config: agent.TurnConfig{Model: "opus"}, Attachments: []agent.Attachment{shot}}},
		{TurnID: "t2", QueuedAt: time.UnixMilli(3000), Held: true, Steering: true, Request: agent.TurnRequest{ChatID: "claude:a", Agent: agent.KindCodex, Prompt: "second"}},
	}
	if err := db.SaveQueue("claude:a", turns); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(changed, []ChatID{"claude:a"}) {
		t.Fatalf("changed = %v, want the chat's row", changed)
	}
	q, err := db.Queue("claude:a")
	if err != nil {
		t.Fatal(err)
	}
	if q.QueueRevision != 1 || len(q.Queued) != 2 || q.Queued[0].Prompt != "first" || len(q.Queued[0].Attachments) != 1 ||
		q.Queued[0].Agent != string(agent.KindClaude) || q.Queued[0].Model != "opus" ||
		q.Queued[1].Agent != string(agent.KindCodex) || q.Queued[1].Model != "" ||
		q.Queued[0].Steering || !q.Queued[1].Steering ||
		q.Queued[0].Attachments[0] != shot || !q.Queued[1].QueuedAt.Equal(time.UnixMilli(3000)) {
		t.Fatalf("chats.queue = %+v", q)
	}
	loaded, err := db.LoadQueues()
	if err != nil || len(loaded["claude:a"]) != 2 || !loaded["claude:a"][1].Held || loaded["claude:a"][0].Request.Config.Model != "opus" {
		t.Fatalf("LoadQueues = %+v, %v", loaded, err)
	}

	if err := db.SaveQueue("claude:a", nil); err != nil {
		t.Fatal(err)
	}
	row, _ := db.Info("claude:a")
	if row.QueuedCount != 0 || row.QueueRevision != 2 {
		t.Fatalf("row after emptying = %d at %d, want 0 at 2", row.QueuedCount, row.QueueRevision)
	}
	if q, _ := db.Queue("claude:a"); q.Queued == nil || q.QueueRevision != 2 {
		t.Fatalf("empty queue = %+v, want [] at 2", q)
	}

	// A new chat's queue under its temporary id has no row to announce.
	changed = nil
	if err := db.SaveQueue("temp-1", turns[:1]); err != nil || len(changed) != 0 {
		t.Fatalf("temporary id: err %v, changed %v", err, changed)
	}
}

// state.sql runs on every open: twice changes nothing, a column it gained is
// added to an older file with its rows kept, a column that differs stops the
// open, and a table or column it lacks is kept as it is.
func TestOpenStateAddsColumnsAndRefusesDifferences(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, StateFile)
	if _, err := openState(path); err != nil {
		t.Fatal(err)
	}
	if _, err := openState(path); err != nil {
		t.Fatalf("second open: %v", err)
	}

	older := filepath.Join(t.TempDir(), StateFile)
	raw := sqlitedb.Open(older)
	if _, err := raw.Exec(`CREATE TABLE project_marks (path TEXT PRIMARY KEY, picked_at INTEGER) WITHOUT ROWID;
		INSERT INTO project_marks VALUES ('/tmp/p', 1000)`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	if _, err := openState(older); err != nil {
		t.Fatalf("open an older file: %v", err)
	}
	db, err := Open(filepath.Dir(older))
	if err != nil {
		t.Fatal(err)
	}
	var pinned *int64
	var picked int64
	if err := db.db.QueryRow(`SELECT picked_at, pinned_at FROM state.project_marks WHERE path = '/tmp/p'`).Scan(&picked, &pinned); err != nil ||
		picked != 1000 || pinned != nil {
		t.Fatalf("older row = %d, %v (%v)", picked, pinned, err)
	}
	db.Close()

	retyped := filepath.Join(t.TempDir(), StateFile)
	raw = sqlitedb.Open(retyped)
	if _, err := raw.Exec(`CREATE TABLE chat_queues (chat_id TEXT PRIMARY KEY, rev TEXT NOT NULL) WITHOUT ROWID`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	if _, err := openState(retyped); err == nil {
		t.Error("retyped column: open succeeded, want refused")
	}
}

// What a newer host added before an update rolled back stays, rows and all:
// a column or table state.sql doesn't name is kept, not dropped.
func TestOpenStateKeepsWhatANewerHostAdded(t *testing.T) {
	path := filepath.Join(t.TempDir(), StateFile)
	raw := sqlitedb.Open(path)
	if _, err := raw.Exec(`CREATE TABLE project_marks (path TEXT PRIMARY KEY, picked_at INTEGER, color TEXT) WITHOUT ROWID;
		INSERT INTO project_marks VALUES ('/tmp/p', 1000, 'blue');
		CREATE TABLE newer_feature (id INTEGER);
		INSERT INTO newer_feature VALUES (7)`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	kept, err := openState(path)
	if err != nil {
		t.Fatalf("open after a newer host: %v", err)
	}
	if !slices.Contains(kept, "project_marks.color") || !slices.Contains(kept, "newer_feature") {
		t.Fatalf("kept %v: want the newer column and table named", kept)
	}

	raw = sqlitedb.Open(path)
	defer raw.Close()
	var color string
	var id int
	if err := raw.QueryRow(`SELECT color FROM project_marks WHERE path = '/tmp/p'`).Scan(&color); err != nil || color != "blue" {
		t.Fatalf("the newer column: %q, %v", color, err)
	}
	if err := raw.QueryRow(`SELECT id FROM newer_feature`).Scan(&id); err != nil || id != 7 {
		t.Fatalf("the newer table: %d, %v", id, err)
	}
}

// The attach survives a home folder with an apostrophe in it.
func TestStateAttachesFromAPathWithAnApostrophe(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "jo's home")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Pick("/tmp/p", time.Now()); err != nil {
		t.Fatal(err)
	}
}

// Each state table has one writer: no other file in the package
// inserts, updates or deletes it.
func TestStateTablesHaveOneWriter(t *testing.T) {
	writers := map[string][]string{
		"chat_sessions":       {"chatsessions.go"},
		"chat_marks":          {"marks.go", "import.go", "delete.go"},
		"chat_events":         {"chatevents.go", "delete.go"},
		"project_marks":       {"projectmarks.go"},
		"voice_numbers":       {"voice.go", "delete.go"},
		"queued_turns":        {"queue.go"},
		"chat_queues":         {"queue.go"},
		"schedules":           {"schedules.go"},
		"action_runs":         {"actionruns.go"},
		"action_counts":       {"actionruns.go"},
		"app_devices":         {"appdevices.go"},
		"app_builds":          {"appbuilds.go"},
		"reminders":           {"reminders.go"},
		"plugin_keys":         {"pluginkeys.go"},
		"mcp_tokens":          {"mcptokens.go"},
		"mcp_retired_refresh": {"mcptokens.go"},
		"idempotency_keys":    {"idempotency.go"},
		"turn_chats":          {"idempotency.go"},
		"host_name":           {"hostname.go"},
		"options":             {"options.go"},
	}
	shape, err := stateShape()
	if err != nil {
		t.Fatal(err)
	}
	for table := range shape {
		if _, ok := writers[table]; !ok {
			t.Errorf("state table %s has no writer listed here", table)
		}
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for table, allowed := range writers {
			write := regexp.MustCompile(`(?i)(INSERT INTO|UPDATE|DELETE FROM)\s+state\.` + table + `\b`)
			if write.Match(src) && !slices.Contains(allowed, file) {
				t.Errorf("%s writes state.%s; only %v may", file, table, allowed)
			}
		}
	}
}

var generatedIDFormat = regexp.MustCompile(`^[0-9a-f]{32}$`)

func TestScheduleIDsSurviveFormatChange(t *testing.T) {
	db := newStore(t)
	at := time.UnixMilli(1000)
	old, err := db.SaveSchedule(Schedule{Title: "older"}, at)
	if err != nil {
		t.Fatal(err)
	}
	const uuid = "358e088b-29a7-4bd0-bd6b-b737fbb5517f"
	if _, err := db.db.Exec("UPDATE state.schedules SET id=? WHERE id=?", uuid, old.ID); err != nil {
		t.Fatal(err)
	}
	fresh, err := db.SaveSchedule(Schedule{Title: "new"}, at)
	if err != nil || !generatedIDFormat.MatchString(fresh.ID) {
		t.Fatalf("new schedule %q: %v", fresh.ID, err)
	}
	for _, id := range []string{uuid, fresh.ID} {
		got, err := db.SaveSchedule(Schedule{ID: id, Title: "updated"}, at)
		if err != nil || got.ID != id {
			t.Fatalf("updating %q: got %q, %v", id, got.ID, err)
		}
		if err := db.DeleteSchedule(id); err != nil {
			t.Fatal(err)
		}
	}
}

// The host's name is the last one saved, and a clear leaves none.
func TestHostNameIsTheLastSaved(t *testing.T) {
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, step := range []struct{ set, want string }{
		{"", ""}, {"Build Box", "Build Box"}, {"Studio", "Studio"}, {"", ""},
	} {
		if err := db.SetHostName(step.set); err != nil {
			t.Fatal(err)
		}
		if got, err := db.HostName(); err != nil || got != step.want {
			t.Fatalf("after setting %q: %q, %v; want %q", step.set, got, err, step.want)
		}
	}
}
