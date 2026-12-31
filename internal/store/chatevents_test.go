package store

import (
	"slices"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/session"
)

var wholeFork = ForkPoint{rows: -1, marks: -1}

// syncAt imports a chat whose text rows carry the given times.
func syncAt(t *testing.T, db *Store, id string, ats ...int64) {
	t.Helper()
	events := make([]agent.Event, len(ats))
	for i, at := range ats {
		events[i] = agent.Event{Kind: agent.EventText, Text: "reply", At: at}
	}
	if err := db.Sync(session.Meta{Agent: agent.KindClaude, ID: id, Cwd: "/tmp", UpdatedAt: time.UnixMilli(ats[len(ats)-1]),
		SizeBytes: int64(len(ats))}, events); err != nil {
		t.Fatal(err)
	}
}

// eventTimes is the times of a chat's rows, a chat event's negative.
func eventTimes(t *testing.T, db *Store, id ChatID) ([]int64, Page) {
	t.Helper()
	page, err := db.Messages(id, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var out []int64
	for i, m := range page.Events {
		if m.Index != i {
			t.Fatalf("row %d has index %d", i, m.Index)
		}
		if m.Kind == string(agent.EventChatEvent) {
			m.At = -m.At
		}
		out = append(out, m.At)
	}
	if page.EventCount != len(out) {
		t.Fatalf("event_count %d for %d rows", page.EventCount, len(out))
	}
	return out, page
}

func want(t *testing.T, got []int64, want ...int64) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Fatalf("rows at %v, want %v", got, want)
	}
}

// The fork's row sits after the copied rows and stays there as the chat
// grows, so a phone holding it reads only what's new.
func TestAForkEventKeepsItsPlaceAsTheChatGrows(t *testing.T) {
	db := newStore(t)
	if err := db.RecordFork("claude:b", ForkEvent{FromChat: "claude:a"}, session.Settings{}, wholeFork, time.UnixMilli(25)); err != nil {
		t.Fatal(err)
	}
	syncAt(t, db, "b", 10, 20)
	got, before := eventTimes(t, db, "claude:b")
	want(t, got, 10, 20, -25)
	syncAt(t, db, "b", 10, 20, 30)
	got, after := eventTimes(t, db, "claude:b")
	want(t, got, 10, 20, -25, 30)
	if after.Generation != before.Generation {
		t.Fatal("an append made the phone reload the chat")
	}
	// The same file read before its last row landed is still an older read.
	if err := db.Sync(session.Meta{Agent: agent.KindClaude, ID: "b", Cwd: "/tmp", UpdatedAt: time.UnixMilli(30), SizeBytes: 3},
		[]agent.Event{{Kind: agent.EventText, Text: "reply", At: 10}, {Kind: agent.EventText, Text: "reply", At: 20}}); err != nil {
		t.Fatal(err)
	}
	got, _ = eventTimes(t, db, "claude:b")
	want(t, got, 10, 20, -25, 30)
}

// A sweep can import the copy before its event is saved.
func TestAForkEventSavedAfterTheImportIsReadIn(t *testing.T) {
	db := newStore(t)
	syncAt(t, db, "b", 10, 20)
	if err := db.RecordFork("claude:b", ForkEvent{FromChat: "claude:a"}, session.Settings{}, wholeFork, time.UnixMilli(25)); err != nil {
		t.Fatal(err)
	}
	fps, err := db.Fingerprints()
	if err != nil || Unchanged(fps[key("claude", "b")], session.Meta{UpdatedAt: time.UnixMilli(20), SizeBytes: 2}) {
		t.Fatalf("the next sweep would skip the copy (%v)", err)
	}
	syncAt(t, db, "b", 10, 20)
	got, _ := eventTimes(t, db, "claude:b")
	want(t, got, 10, 20, -25)
}

// A fork of a fork shows both, whether or not the first is still there, and
// a rebuilt cache has them again.
func TestForkEventsAreCopiedDeletedAndSurviveARebuild(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []struct {
		id, from string
		at       int64
	}{{"b", "a", 25}, {"c", "b", 35}} {
		if err := db.RecordFork(ChatID("claude:"+f.id), ForkEvent{FromChat: ChatID("claude:" + f.from)}, session.Settings{}, wholeFork, time.UnixMilli(f.at)); err != nil {
			t.Fatal(err)
		}
	}
	syncAt(t, db, "b", 10, 30)
	if err := db.Delete("claude:b"); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := db.db.QueryRow(`SELECT COUNT(*) FROM state.chat_events WHERE session_id = 'b'`).Scan(&left); err != nil || left != 0 {
		t.Fatalf("a deleted chat left %d events (%v)", left, err)
	}
	if _, err := db.db.Exec(`PRAGMA user_version = 1`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if db, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	syncAt(t, db, "c", 10, 30, 40)
	got, _ := eventTimes(t, db, "claude:c")
	want(t, got, 10, -25, 30, -35, 40)
}
