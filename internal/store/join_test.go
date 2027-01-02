package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/session"
)

const (
	original ChatID = "claude:abc"
	second   ChatID = "codex:xyz"
)

func source(id ChatID, n int, prompts ...int) Entry {
	meta := session.Meta{Agent: id.Kind(), ID: id.SessionID(), Cwd: "/srv/example", UpdatedAt: time.UnixMilli(int64(1000 + n)), SizeBytes: int64(n)}
	events := make([]agent.Event, n)
	for i := range events {
		kind := agent.EventText
		if slices.Contains(prompts, i) {
			kind = agent.EventUserMessage
		}
		events[i] = agent.Event{Kind: kind, At: int64(100 + i), Text: fmt.Sprintf("%s row %d", meta.ID, i)}
	}
	return Entry{Meta: meta, Events: events}
}

func switched(t *testing.T, db *Store) (ChatID, map[ChatID]Entry) {
	t.Helper()
	a, b := source(original, 120, 0, 57), source(second, 85, 0, 48)
	b.Events[56].Kind = agent.EventTurnStarted
	b.Events[84].Kind = agent.EventTurnFinished
	for _, e := range []Entry{a, b} {
		e.Events[2] = agent.Event{Kind: agent.EventToolCall, Tool: &agent.ToolCall{CallID: "same", Name: "read"}}
		e.Events[3] = agent.Event{Kind: agent.EventToolResult, Tool: &agent.ToolCall{CallID: "same", Output: e.Meta.ID}}
	}
	if err := db.SyncBatch([]Entry{a}); err != nil {
		t.Fatal(err)
	}
	id := assignedID(t, db, original)
	src := map[ChatID]Entry{original: a, second: b}
	if err := db.CommitSwitch(id, chatswitch.Head{Agent: original.Kind()}, second, time.UnixMilli(400), src, nil); err != nil {
		t.Fatal(err)
	}
	return id, src
}

// Seed a gap to test range assembly independently of the resume policy.
func threeRanges(t *testing.T, db *Store) (ChatID, map[ChatID]Entry) {
	t.Helper()
	id, src := switched(t, db)
	a := source(original, 170, 0, 57, 160)
	copy(a.Events, src[original].Events)
	for i := 120; i < 160; i++ {
		a.Events[i].Text = "excludedterminal"
	}
	a.Events[160].Text = "visiblelast"
	src[original] = a
	b := src[second]
	if _, err := db.db.Exec(`UPDATE state.chat_sessions SET end_idx=?,end_chain=? WHERE chat_id=? AND position=1`, len(b.Events), chainOf(eventRows(b.Events), 85), id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`INSERT INTO state.chat_sessions (chat_id,position,agent,session_id,started_at,start_idx,start_chain)
		VALUES (?,2,?,?,500,160,?)`, id, a.Meta.Agent, a.Meta.ID, chainOf(eventRows(a.Events), 160)); err != nil {
		t.Fatal(err)
	}
	if err := db.SyncJoined(id, 2, src); err != nil {
		t.Fatal(err)
	}
	return id, src
}

func TestJoinedPagesAndOutline(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	id, src := threeRanges(t, db)
	db = rebuildCache(t, db, dir)
	if err := db.SyncJoined(id, 2, src); err != nil {
		t.Fatal(err)
	}
	checkChatCountsForRanges(t, db, 3)
	p, err := db.Tail(original, 40)
	if err != nil || p.FirstIndex != 177 || p.NextIndex != 217 || len(p.Events) != 40 {
		t.Fatalf("tail %d..%d: %v", p.FirstIndex, p.NextIndex, err)
	}
	all := p.Events
	for _, start := range []int{57, 0} {
		p, err = db.Before(original, all[0].Index, 120)
		if err != nil || p.FirstIndex != start || p.NextIndex != all[0].Index {
			t.Fatalf("before %d: %d..%d, %v", all[0].Index, p.FirstIndex, p.NextIndex, err)
		}
		all = append(p.Events, all...)
	}
	if len(all) != 217 {
		t.Fatalf("backward got %d", len(all))
	}
	for i := 0; i < 217; {
		next, err := db.Messages(original, i, 31)
		if err != nil || next.NextIndex <= i || !slices.Equal(next.Events, all[i:next.NextIndex]) {
			t.Fatalf("forward at %d: %v", i, err)
		}
		i = next.NextIndex
	}
	for i, m := range all {
		if i != m.Index || strings.Contains(m.Text, "excludedterminal") {
			t.Fatal(m)
		}
		if i == 120 || i == 206 {
			var ev ChatEvent
			if json.Unmarshal([]byte(m.Text), &ev) != nil || ev.Type != ChatEventSwitch {
				t.Fatal(m)
			}
			if i == 120 {
				var change SwitchEvent
				if err := json.Unmarshal(ev.Data, &change); err != nil || change.From.Agent != original.Kind() || change.To.Agent != second.Kind() {
					t.Fatalf("rebuilt switch: %s, %v", ev.Data, err)
				}
			} else if string(ev.Data) != `"claude"` {
				t.Fatalf("range without a snapshot changed: %s", ev.Data)
			}
		}
	}
	if page, err := db.Before(original, 207, 1); err != nil || page.FirstIndex != 206 {
		t.Fatalf("divider: %d, %v", page.FirstIndex, err)
	}
	if page, err := db.Tail(original, 2); err != nil || page.FirstIndex != 207 {
		t.Fatalf("widen: %d, %v", page.FirstIndex, err)
	}
	out, err := db.Outline(original)
	if err != nil || len(out.Prompts) != 5 || out.Generation != p.Generation {
		t.Fatalf("outline: %+v, %v", out, err)
	}
	for i, want := range []int{0, 57, 121, 169, 207} {
		prompt := out.Prompts[i]
		if prompt.Index != want || prompt.Reply == "" {
			t.Fatal(prompt)
		}
		page, err := db.Messages(original, want, 1)
		if err != nil || len(page.Events) != 1 || page.Events[0].Text != prompt.Prompt {
			t.Fatalf("jump to %d: %v", want, err)
		}
	}
	for term, want := range map[string]int{"excludedterminal": 0, "visiblelast": 1} {
		list, err := db.Chats(ChatQuery{Search: term})
		if err != nil || len(list.Chats) != want {
			t.Fatalf("search %s: %v, %v", term, list.Chats, err)
		}
	}
	for key, output := range map[string]string{"same": "abc", "1:same": "xyz"} {
		calls, err := db.ToolCalls(original, []string{key})
		if err != nil || len(calls) != 2 || !strings.Contains(calls[1].Tool, output) {
			t.Fatalf("tool %q: %+v, %v", key, calls, err)
		}
	}
	if src[second].Events[2].Tool.CallID != "same" {
		t.Fatal("mutated provider event")
	}
}

func checkChatCountsForRanges(t *testing.T, db *Store, n int) {
	t.Helper()
	var count int
	if err := db.db.QueryRow("SELECT count(*) FROM state.chat_sessions").Scan(&count); err != nil || count != n {
		t.Fatalf("%d ranges: %v", count, err)
	}
	list, err := db.Chats(ChatQuery{})
	if err != nil || len(list.Chats) != 1 || list.Chats[0].ID != original {
		t.Fatalf("drawer %+v: %v", list, err)
	}
}

func TestJoinedRefreshAndRecovery(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	id, src := switched(t, db)
	read := func() Page {
		t.Helper()
		p, err := db.Messages(original, 0, 500)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	before := read()
	a, b := src[original], src[second]
	a.Events = append(a.Events, agent.Event{Kind: agent.EventUserMessage, Text: "unrelated"})
	a.Meta.Title = "unrelated"
	a.Meta.UpdatedAt = time.UnixMilli(8000)
	src[original] = a
	if err := db.SyncBatch([]Entry{a, b}); err != nil {
		t.Fatal(err)
	}
	if err := db.SyncJoined(id, 1, src); err != nil {
		t.Fatal(err)
	}
	if got := read(); !slices.Equal(got.Events, before.Events) || got.Generation != before.Generation {
		t.Fatal("closed session changed history")
	}
	checkChatCountsForRanges(t, db, 2)
	if err := db.SetStatus(second, b.Meta.Cwd, agent.ChatAwaitingApproval, time.UnixMilli(1200), TurnObservation{}); err != nil {
		t.Fatal(err)
	}
	if err := db.SetStatus(original, a.Meta.Cwd, agent.ChatCompleted, time.UnixMilli(8000), TurnObservation{}); err != nil {
		t.Fatal(err)
	}
	if c, err := db.Info(original); err != nil || c.Status != agent.ChatAwaitingApproval || c.Title == "unrelated" {
		t.Fatalf("late callback: %+v %v", c, err)
	}
	stale := b
	b.Events = append(b.Events, agent.Event{Kind: agent.EventText, Text: "newest"})
	b.Meta.SizeBytes++
	src[second] = b
	if err := db.SyncJoined(id, 1, src); err != nil {
		t.Fatal(err)
	}
	after := read()
	if after.Generation != before.Generation || after.EventCount != 207 || after.Events[206].Text != "newest" {
		t.Fatal("append reset or missing")
	}
	if err := db.SyncJoined(id, 1, map[ChatID]Entry{second: stale}); err != nil {
		t.Fatal(err)
	}
	if got := read(); got.Generation != after.Generation || !slices.Equal(got.Events, after.Events) {
		t.Fatal("late file read truncated the active range")
	}
	b.Events[4].Text = "changed"
	if err := db.SyncJoined(id, 1, src); err != nil {
		t.Fatal(err)
	}
	if got := read(); got.Generation != after.Generation+1 || got.Events[125].Text != "changed" {
		t.Fatal("rewrite not detected")
	}
	a.Events[5].Text = "unexpected"
	b.Events = append(b.Events, agent.Event{Kind: agent.EventText, Text: "after the rewrite"})
	b.Meta.SizeBytes++
	src[second] = b
	if err := db.SyncJoined(id, 1, src); err != nil {
		t.Fatalf("a rewritten closed session stopped its chat: %v", err)
	}
	if got := read(); got.Events[5].Text == "unexpected" || got.Events[len(got.Events)-1].Text != "after the rewrite" {
		t.Fatal("rewritten closed row leaked, or the new reply is missing")
	}
	delete(src, original)
	if n, err := db.Prune(nil); err != nil || n != 0 {
		t.Fatalf("pruned %d: %v", n, err)
	}
	if err := db.SyncJoined(id, 1, src); err != nil {
		t.Fatal(err)
	}
	if read().EventCount != 208 {
		t.Fatal("lost cached rows")
	}
	db = rebuildCache(t, db, dir)
	if err := db.SyncJoined(id, 1, src); err != nil {
		t.Fatal(err)
	}
	page := read()
	if len(page.Events) != 89 || !strings.Contains(page.Events[0].Text, string(ChatEventMissing)) || page.Events[88].Text != "after the rewrite" {
		t.Fatal("missing history not marked")
	}
	checkChatCountsForRanges(t, db, 2)
}

func TestSwitchRollbackAndStalePosition(t *testing.T) {
	db := newStore(t)
	a, b := source(original, 3, 0), source(second, 1, 0)
	if err := db.SyncBatch([]Entry{a}); err != nil {
		t.Fatal(err)
	}
	id := assignedID(t, db, original)
	src := map[ChatID]Entry{original: a, second: b}
	attempt := SwitchAttempt{Key: SwitchKey{Scope: "device:phone", Key: "retry", Hash: []byte("request")}, TurnID: "reserved"}
	commit := func() error {
		return db.CommitSwitch(id, chatswitch.Head{Agent: original.Kind()}, second, time.UnixMilli(500), src, &attempt)
	}
	if err := db.SaveQueue(string(original), []agent.StoredTurn{{TurnID: "pending"}}); err != nil {
		t.Fatal(err)
	}
	if err := commit(); !errors.Is(err, chatswitch.ErrBusy) {
		t.Fatalf("queued: %v", err)
	}
	if err := db.SaveQueue(string(original), nil); err != nil {
		t.Fatal(err)
	}
	// Neither ever reads as done, a workflow because its process died. The
	// record of them says nothing about what runs now.
	if _, err := db.SyncSubagents(a.Meta, []session.Child{{Key: "helper", CallID: "task"}, {Key: "step", CallID: "workflow", RunID: "run"}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`CREATE TRIGGER fail_switch BEFORE INSERT ON events BEGIN SELECT RAISE(ABORT,'stop'); END`); err != nil {
		t.Fatal(err)
	}
	if err := commit(); err == nil {
		t.Fatal("ignored cache failure")
	}
	if _, err := db.db.Exec("DROP TRIGGER fail_switch"); err != nil {
		t.Fatal(err)
	}
	checkChatCountsForRanges(t, db, 1)
	if _, ok, err := db.SwitchReceipt(attempt.Key); err != nil || ok || db.HookAlias(original) != original || db.HookAlias(second) != second {
		t.Fatalf("failed commit left a receipt or changed terminal routing: %v", err)
	}
	if got, err := db.CurrentSession(id); err != nil || got != original {
		t.Fatalf("rollback: %s %v", got, err)
	}
	results := make(chan error, 2)
	for range 2 {
		go func() { results <- commit() }()
	}
	first, other := <-results, <-results
	if first != nil {
		first, other = other, first
	}
	if first != nil || !errors.Is(other, chatswitch.ErrStale) {
		t.Fatalf("concurrent: %v and %v", first, other)
	}
	checkChatCountsForRanges(t, db, 2)
}

func TestSwitchDoesNotMixCallIDsOrReplyPreviews(t *testing.T) {
	db := newStore(t)
	a, b := source(original, 3, 0), source(second, 3, 1)
	a.Events[1] = agent.Event{Kind: agent.EventToolCall, Tool: &agent.ToolCall{CallID: "1:shared"}}
	b.Events[0].Text = "provider preamble"
	b.Events[2] = agent.Event{Kind: agent.EventToolCall, Tool: &agent.ToolCall{CallID: "shared"}}
	if err := db.SyncBatch([]Entry{a}); err != nil {
		t.Fatal(err)
	}
	id := assignedID(t, db, original)
	src := map[ChatID]Entry{original: a, second: b}
	commit := func() error {
		return db.CommitSwitch(id, chatswitch.Head{Agent: original.Kind()}, second, time.UnixMilli(500), src, nil)
	}
	if err := commit(); !errors.Is(err, ErrBoundary) {
		t.Fatalf("ambiguous call id: %v", err)
	}
	b.Events[2].Tool.CallID = "safe"
	if err := commit(); err != nil {
		t.Fatal(err)
	}
	out, err := db.Outline(original)
	if err != nil || len(out.Prompts) != 2 || out.Prompts[0].Reply != a.Events[2].Text {
		t.Fatalf("crossed divider: %+v %v", out, err)
	}
	b.Events[2].Tool.CallID = "shared"
	if err := db.SyncJoined(id, 1, map[ChatID]Entry{second: b}); !errors.Is(err, ErrBoundary) {
		t.Fatalf("cached call collision: %v", err)
	}
}

func TestReusableSessionNeedsAnUnchangedFile(t *testing.T) {
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	id, src := switched(t, db)
	ranges, err := db.ChatSessions(id)
	if err != nil {
		t.Fatal(err)
	}
	saved := src[original]
	check := func(want ChatID) {
		t.Helper()
		if got := ReusableSession(ranges, original.Kind(), saved.Meta.Cwd, src); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	check(original)
	for _, change := range []func(*Entry){
		func(e *Entry) { e.Meta.SizeBytes++ },
		func(e *Entry) { e.Meta.UpdatedAt = e.Meta.UpdatedAt.Add(time.Nanosecond) },
		func(e *Entry) { e.Meta.Cwd += "/other" },
		func(e *Entry) { e.Events = e.Events[:len(e.Events)-1] },
		func(e *Entry) { e.Events[0].Text = "edited" },
	} {
		e := saved
		e.Events = slices.Clone(saved.Events)
		change(&e)
		src[original] = e
		check("")
	}
	src[original] = saved
	ranges[0].EndMtime = nil
	check("")
}

func TestEmptyHeadAfterCacheRebuild(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := source(original, 1, 0)
	if err := db.SyncBatch([]Entry{a}); err != nil {
		t.Fatal(err)
	}
	id := assignedID(t, db, original)
	src := map[ChatID]Entry{original: a, second: source(second, 0)}
	if err := db.CommitSwitch(id, chatswitch.Head{Agent: original.Kind()}, second, time.Now(), src, nil); err != nil {
		t.Fatal(err)
	}
	db = rebuildCache(t, db, dir)
	delete(src, second)
	if err := db.SyncJoined(id, 1, src); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.EmptyHead(original); err != nil || !ok {
		t.Fatalf("empty: %v %v", ok, err)
	}
	if p, err := db.Messages(original, 0, 10); err != nil || len(p.Events) != 2 || !strings.Contains(p.Events[1].Text, string(ChatEventSwitch)) {
		t.Fatalf("rebuilt history: %+v, %v", p, err)
	}
}

// An agent that has the chat again goes on in it whatever became of the rows
// before it left, which the chat still shows as they were.
func TestReturnGoesOnAfterAChangedPrefix(t *testing.T) {
	for name, change := range map[string]func([]agent.Event){
		"late result":  func(e []agent.Event) { e[3].Tool = &agent.ToolCall{CallID: "same", Output: "reported"} },
		"other call":   func(e []agent.Event) { e[3].Tool = &agent.ToolCall{CallID: "other", Output: "reported"} },
		"message text": func(e []agent.Event) { e[5].Text += " and more" },
	} {
		t.Run(name, func(t *testing.T) {
			db := newStore(t)
			id, src := switched(t, db)
			then := src[original]
			attempt := SwitchAttempt{Key: SwitchKey{Scope: "device:phone", Key: "back", Hash: []byte("back")}, TurnID: "back", Resume: true}
			if err := db.CommitSwitch(id, chatswitch.Head{Agent: second.Kind(), Position: 1}, original, time.UnixMilli(600), src, &attempt); err != nil {
				t.Fatal(err)
			}
			now := then
			now.Events = append(slices.Clone(then.Events), agent.Event{Kind: agent.EventUserMessage, Text: "back again", At: 700})
			now.Meta.SizeBytes++
			change(now.Events)
			now.At = func(size int64) ([]agent.Event, error) {
				if size != then.Meta.SizeBytes {
					t.Fatalf("read at %d", size)
				}
				return then.Events, nil
			}
			src[original] = now
			before, err := db.Messages(original, 0, 500)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.SyncJoined(id, 2, src); err != nil {
				t.Fatal(err)
			}
			after, err := db.Messages(original, 0, 500)
			if err != nil {
				t.Fatal(err)
			}
			last := len(after.Events) - 1
			if last != len(before.Events) || !slices.Equal(after.Events[:last], before.Events) || after.Events[last].Text != "back again" {
				t.Fatalf("%d rows, then %d ending %q", len(before.Events), len(after.Events), after.Events[last].Text)
			}
		})
	}
}

// A file read while it's being written again can have fewer rows than the chat
// left in it. That read is refused, and the next whole one is as if it never was.
func TestAFileReadHalfWrittenChangesNothing(t *testing.T) {
	db, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	id, src := threeRanges(t, db)
	read := func() ([]ChatSession, Page) {
		t.Helper()
		ranges, err := db.ChatSessions(id)
		if err != nil {
			t.Fatal(err)
		}
		page, err := db.Tail(original, 500)
		if err != nil {
			t.Fatal(err)
		}
		return ranges, page
	}
	ranges, page := read()

	whole := src[original]
	whole.At = func(size int64) ([]agent.Event, error) { return whole.Events[:size], nil }
	for _, rows := range []int{0, 1, 119} {
		half := whole
		half.Events = whole.Events[:rows]
		if err := db.SyncJoined(id, 2, map[ChatID]Entry{original: half, second: src[second]}); !errors.Is(err, ErrBoundary) {
			t.Fatalf("read with %d rows: %v, want ErrBoundary", rows, err)
		}
		if r, p := read(); !reflect.DeepEqual(r, ranges) || !reflect.DeepEqual(p, page) {
			t.Fatalf("a read with %d rows changed the chat", rows)
		}
	}
	if err := db.SyncJoined(id, 2, map[ChatID]Entry{original: whole, second: src[second]}); err != nil {
		t.Fatal(err)
	}
	if r, p := read(); !reflect.DeepEqual(r, ranges) || !reflect.DeepEqual(p.Events, page.Events) {
		t.Fatal("the whole file reads differently after a half-written one")
	}
}
