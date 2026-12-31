package store

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/session"
)

func TestAgentHistoryVisits(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	id, src := threeRanges(t, db)
	if _, err := db.AgentHistory(second, HistoryQuery{}); !errors.Is(err, errkind.ErrDenied) {
		t.Fatal(err)
	}
	if _, err := db.AgentHistory(id, HistoryQuery{}); !errors.Is(err, historyPending) {
		t.Fatal("assigned ID is not an agent", err)
	}
	window, err := db.AgentHistory(original, HistoryQuery{Handoff: true})
	if err != nil || window.PreviousStart != 0 || window.PreviousEnd != 120 || window.Floor != 121 || window.End != 206 || len(window.Rows) != 85 {
		t.Fatalf("%+v %v", window, err)
	}
	for _, row := range window.Rows {
		if row.Own || row.Agent != second.Kind() || strings.Contains(row.Text, "excludedterminal") {
			t.Fatal(row)
		}
	}
	start, end := 118, 125
	q := HistoryQuery{Version: window.Version, Start: &start, End: &end}
	page, err := db.AgentHistory(original, q)
	if err != nil || len(page.Rows) != 7 || page.Rows[2].Kind != string(ChatEventSwitch) || !page.Rows[0].Own || page.Rows[3].Own || page.Rows[5].Index != 123 {
		t.Fatal(page, err)
	}
	db = rebuildCache(t, db, dir)
	if err := db.SyncJoined(id, 2, src); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AgentHistory(original, q); !errors.Is(err, staleHistory) {
		t.Fatal("stale cache", err)
	}
}

func TestAgentHistorySnapshot(t *testing.T) {
	db := newStore(t)
	db.SameRow(func(_ string, _, _ Message) bool { return true })
	a := source(original, 103, 0, 90)
	a.Events[4] = agent.Event{Kind: agent.EventToolResult, Tool: &agent.ToolCall{CallID: "call"}}
	write := func() {
		t.Helper()
		a.Meta.UpdatedAt = a.Meta.UpdatedAt.Add(time.Second)
		a.Meta.SizeBytes++
		if err := db.SyncBatch([]Entry{a}); err != nil {
			t.Fatal(err)
		}
	}
	write()
	first, err := db.AgentHistory(original, HistoryQuery{})
	if err != nil || len(first.Rows) != HistoryRows || first.Rows[0].Index != 3 {
		t.Fatal(err)
	}
	a.Events = append(a.Events, reply("later"))
	write()
	before := 3
	q := HistoryQuery{Before: &before, Version: first.Version}
	older, err := db.AgentHistory(original, q)
	if err != nil || len(older.Rows) != 3 || older.Rows[0].Index != 0 {
		t.Fatal("append", err)
	}
	a.Events[4].Tool.Output = "late"
	write()
	if _, err := db.AgentHistory(original, q); !errors.Is(err, staleHistory) {
		t.Fatal("silent rewrite", err)
	}
}

func TestAgentHistoryForkAndMissing(t *testing.T) {
	db := newStore(t)
	id, src := switched(t, db)
	delete(src, original)
	if err := db.SyncJoined(id, 1, src); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AgentHistory(second, HistoryQuery{Handoff: true}); err != nil {
		t.Fatal(err)
	}
	other := ChatID("claude:other")
	if err := db.RecordFork(other, ForkEvent{FromChat: original}, session.Settings{}, wholeFork, time.UnixMilli(100)); err != nil {
		t.Fatal(err)
	}
	if err := db.SyncBatch([]Entry{source(other, 3, 0)}); err != nil {
		t.Fatal(err)
	}
	p, err := db.AgentHistory(other, HistoryQuery{})
	if err != nil || len(p.Rows) != 4 || p.Rows[1].Kind != string(ChatEventFork) || p.Rows[1].Text != "" {
		t.Fatal(p, err)
	}
}
