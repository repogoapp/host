package chatlive

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/repogoapp/host/internal/agents/claude"
	"github.com/repogoapp/host/internal/chatsync"
	"github.com/repogoapp/host/internal/chatwire"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/testwait"
)

// A recording publisher, so a test can assert what a device would have received.
type capture struct {
	mu        sync.Mutex
	pages     []chatwire.Page
	pagesTo   []device.ID
	tools     []Tool
	subagents []subagentsPush
}

// subagentsPush is one chats.subagents push and the device it went to.
type subagentsPush struct {
	device device.ID
	push   Subagents
}

func (c *capture) Send(d device.ID, method string, payload []byte) error {
	if method == "chats.subagents" {
		var push Subagents
		if err := json.Unmarshal(payload, &push); err != nil {
			return err
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.subagents = append(c.subagents, subagentsPush{device: d, push: push})
		return nil
	}
	if method == "chats.tool" {
		var tool Tool
		if err := json.Unmarshal(payload, &tool); err != nil {
			return err
		}
		c.mu.Lock()
		defer c.mu.Unlock()
		c.tools = append(c.tools, tool)
		return nil
	}
	if method != "chats.appended" {
		return nil
	}
	var page chatwire.Page
	if err := json.Unmarshal(payload, &page); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pages = append(c.pages, page)
	c.pagesTo = append(c.pagesTo, d)
	return nil
}

// receivedBy is the chats.appended pages sent to d.
func (c *capture) receivedBy(d device.ID) []chatwire.Page {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []chatwire.Page
	for i, to := range c.pagesTo {
		if to == d {
			out = append(out, c.pages[i])
		}
	}
	return out
}

func (c *capture) received() []chatwire.Page {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]chatwire.Page(nil), c.pages...)
}

func (c *capture) receivedSubagents() []Subagents {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]Subagents, 0, len(c.subagents))
	for _, p := range c.subagents {
		out = append(out, p.push)
	}
	return out
}

func (c *capture) receivedSubagentsTo() []subagentsPush {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]subagentsPush(nil), c.subagents...)
}

func (c *capture) receivedTools() []Tool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Tool(nil), c.tools...)
}

// newManager serves sessions and db to pub, every hook a no-op.
func newManager(t *testing.T, sessions *session.Store, db *store.Store, pub emit.Transport, turns TurnStream) *Manager {
	return New(t.Context(), Deps{
		Sessions: sessions, Store: db, Emit: emit.New(pub, func() []device.ID { return nil }, slog.Default()), Turns: turns, Log: slog.Default(),
		Attention: func(Attention) {},
		Wire:      chatwire.New(nil),
		Children:  noChildren{},
		Client:    func(device.ID) device.Client { return device.Client{Platform: "ios"} },
	})
}

// noChildren is a ChildSyncer for chats that start no agents.
type noChildren struct{}

func (noChildren) SyncChildren(session.Meta) ([]string, error) { return nil, nil }

// liveHome is a temporary Claude home holding one session, live-1, and the
// store that reads it.
func liveHome(t *testing.T, lines ...string) (string, *session.Store) {
	t.Helper()
	home := t.TempDir()
	writeClaudeSession(t, home, "live-1", lines)
	return home, session.NewStore(claude.NewSessions(filepath.Join(home, ".claude")))
}

// writeClaudeSession appends JSONL lines to a Claude-shaped session file.
func writeClaudeSession(t *testing.T, home, sessionID string, lines []string) string {
	t.Helper()
	dir := filepath.Join(home, ".claude", "projects", "-srv-demo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, sessionID+".jsonl")
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for _, l := range lines {
		if _, err := f.WriteString(l + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// userLine is one prompt in a project outside the temp roots, which session
// discovery leaves out.
func userLine(text string) string {
	b, _ := json.Marshal(map[string]any{
		"type":      "user",
		"cwd":       "/srv/demo",
		"sessionId": "live-1",
		"message":   map[string]any{"role": "user", "content": text},
	})
	return string(b)
}

// The whole point of the package: a file that grows while a device is watching
// produces a push, without the device asking again.
func TestAppendProducesAPush(t *testing.T) {
	home, sessions := liveHome(t, userLine("first"))
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()

	// Seed the cache the way the periodic sweep would.
	metas, _ := sessions.List()
	if len(metas) == 0 {
		t.Fatal("session discovery found nothing in the temporary home")
	}
	events, err := sessions.Events(metas[0])
	if err != nil {
		t.Fatalf("read events: %v", err)
	}
	if err := db.Sync(metas[0], events); err != nil {
		t.Fatalf("seed: %v", err)
	}

	seeded, err := db.Messages("claude:live-1", 0, 100)
	if err != nil {
		t.Fatalf("seed read: %v", err)
	}

	pub := &capture{}
	m := newManager(t, sessions, db, pub, &fakeTurns{})

	caller := device.ID("00112233445566778899aabbccddeeff")
	if _, err := m.Subscribe(caller, "claude:live-1", seeded.NextIndex, false); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer m.Unsubscribe(caller, "")

	// The user keeps talking in their own terminal.
	writeClaudeSession(t, home, "live-1", []string{userLine("second")})

	testwait.For(t, "a push", func() bool { return len(pub.received()) > 0 })

	page := pub.received()[0]
	if len(page.Events) == 0 {
		t.Fatal("pushed a page with no events")
	}
	// Only the tail: the client already had everything up to the cursor, and
	// resending it would duplicate rows on screen.
	if page.Events[0].Index < seeded.NextIndex {
		t.Errorf("push resent event %d, client was already at %d",
			page.Events[0].Index, seeded.NextIndex)
	}
	if page.NextIndex <= seeded.NextIndex {
		t.Errorf("cursor did not advance: %d → %d", seeded.NextIndex, page.NextIndex)
	}
}

// Opening a chat is one call: the subscribe answers with the newest page,
// read after joining, and pushes carry only what lands after it.
func TestOpenAnswersWithThePageAndPushesPastIt(t *testing.T) {
	home, sessions := liveHome(t, userLine("first"))
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	metas, _ := sessions.List()
	if len(metas) == 0 {
		t.Fatal("session discovery found nothing in the temporary home")
	}
	events, _ := sessions.Events(metas[0])
	if err := db.Sync(metas[0], events); err != nil {
		t.Fatal(err)
	}
	want, err := db.Tail("claude:live-1", 100)
	if err != nil {
		t.Fatal(err)
	}

	pub := &capture{}
	m := newManager(t, sessions, db, pub, &fakeTurns{})
	logs := &messages{seen: map[string]bool{}}
	m.log = slog.New(logs)
	caller := device.ID("00112233445566778899aabbccddeeff")
	live, err := m.Open(caller, "claude:live-1", nil, 100, false)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer m.Unsubscribe(caller, "")
	if live.Page == nil || len(live.Page.Events) != len(want.Events) || live.Page.NextIndex != want.NextIndex {
		t.Fatalf("subscribe page = %+v, want the tail %d rows to %d", live.Page, len(want.Events), want.NextIndex)
	}
	if live.Chat == nil || live.Chat.ID != "claude:live-1" || live.Reset || live.Page.CacheEpoch != db.Epoch() {
		t.Fatalf("open = chat %+v, reset %v, epoch %q; want the chat's row, no reset, the cache's epoch",
			live.Chat, live.Reset, live.Page.CacheEpoch)
	}

	writeClaudeSession(t, home, "live-1", []string{userLine("second")})
	testwait.For(t, "a push", func() bool { return len(pub.received()) > 0 })
	for _, page := range pub.received() {
		if len(page.Events) > 0 && page.Events[0].Index < live.Page.NextIndex {
			t.Errorf("push resent row %d, the subscribe page ended at %d", page.Events[0].Index, live.Page.NextIndex)
		}
	}
}

// An open of a chat the cache doesn't hold fails as chats.messages does, and
// leaves no subscription behind.
func TestOpenOfAnUnknownChatHoldsNothing(t *testing.T) {
	_, sessions := liveHome(t, userLine("first"))
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	m := newManager(t, sessions, db, &capture{}, &fakeTurns{})
	caller := device.ID("00112233445566778899aabbccddeeff")
	if _, err := m.Open(caller, "claude:live-1", nil, 100, false); err == nil {
		t.Fatal("subscribed to a chat with no cached rows")
	}
	m.mu.Lock()
	_, held := m.subs[caller]
	if len(m.watches) > 0 {
		held = true
	}
	m.mu.Unlock()
	if held {
		t.Error("a failed tail subscribe kept the device's subscription")
	}
}

func TestUnsubscribeStopsPushes(t *testing.T) {
	home, sessions := liveHome(t, userLine("first"))
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	metas, _ := sessions.List()
	if len(metas) == 0 {
		t.Fatal("session discovery found nothing in the temporary home")
	}
	events, _ := sessions.Events(metas[0])
	if err := db.Sync(metas[0], events); err != nil {
		t.Fatal(err)
	}

	pub := &capture{}
	m := newManager(t, sessions, db, pub, &fakeTurns{})
	logs := &messages{seen: map[string]bool{}}
	m.log = slog.New(logs)

	caller := device.ID("00112233445566778899aabbccddeeff")
	if _, err := m.Subscribe(caller, "claude:live-1", 0, false); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	testwait.For(t, "the tail to start", func() bool { return logs.has("chatlive: watching") })
	m.Unsubscribe(caller, "")
	// A tailer that outlives its subscriber keeps a file handle and a goroutine
	// per chat the user ever opened.
	testwait.For(t, "the tail to stop", func() bool { return logs.has("chatlive: stopped watching") })

	pushed := len(pub.received())
	writeClaudeSession(t, home, "live-1", []string{userLine("after unsubscribe")})
	m.Nudge("claude:live-1")
	if got := len(pub.received()); got != pushed {
		t.Errorf("received %d pushes after unsubscribing", got-pushed)
	}
}

// messages is a slog handler remembering which messages were logged.
type messages struct {
	mu   sync.Mutex
	seen map[string]bool
}

func (h *messages) Enabled(context.Context, slog.Level) bool { return true }
func (h *messages) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *messages) WithGroup(string) slog.Handler            { return h }
func (h *messages) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seen[r.Message] = true
	return nil
}

func (h *messages) has(msg string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.seen[msg]
}

func TestSubscribeRejectsUnknownChat(t *testing.T) {
	sessions := session.NewStore(claude.NewSessions(filepath.Join(t.TempDir(), ".claude")))
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	m := newManager(t, sessions, db, &capture{}, &fakeTurns{})
	if _, err := m.Subscribe("00112233445566778899aabbccddeeff", "claude:nope", 0, false); err == nil {
		t.Error("subscribed to a chat that does not exist")
	}
}

// A hook saying the transcript changed flushes the tail now, without waiting
// for the file poll.
func TestNudgeFlushesWatchers(t *testing.T) {
	home, sessions := liveHome(t, userLine("first"))
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	defer db.Close()
	metas, _ := sessions.List()
	if len(metas) == 0 {
		t.Fatal("session discovery found nothing in the temporary home")
	}
	events, err := sessions.Events(metas[0])
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Sync(metas[0], events); err != nil {
		t.Fatal(err)
	}
	seeded, err := db.Messages("claude:live-1", 0, 100)
	if err != nil {
		t.Fatal(err)
	}

	pub := &capture{}
	m := newManager(t, sessions, db, pub, &fakeTurns{})
	caller := device.ID("00112233445566778899aabbccddeeff")
	if _, err := m.Subscribe(caller, "claude:live-1", seeded.NextIndex, false); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer m.Unsubscribe(caller, "")

	writeClaudeSession(t, home, "live-1", []string{userLine("second")})
	m.Nudge("claude:live-1")
	testwait.For(t, "a nudged push", func() bool { return len(pub.received()) > 0 })
	if page := pub.received()[0]; page.NextIndex <= seeded.NextIndex {
		t.Errorf("cursor did not advance: %d → %d", seeded.NextIndex, page.NextIndex)
	}
}

// A backlog larger than one page reaches the device in one flush: nothing
// else may write to the transcript to trigger the next.
func TestFlushSendsEveryPageOfABacklog(t *testing.T) {
	lines := make([]string, flushPage+120)
	for i := range lines {
		lines[i] = userLine("line")
	}
	_, sessions := liveHome(t, lines...)
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if metas, _ := sessions.List(); len(metas) == 0 {
		t.Fatal("session discovery found nothing in the temporary home")
	}

	pub := &capture{}
	m := newManager(t, sessions, db, pub, &fakeTurns{})
	caller := device.ID("00112233445566778899aabbccddeeff")
	w := &watch{chatID: "claude:live-1", nudge: make(chan struct{}, 1), at: map[device.ID]position{caller: {}}}
	if err := m.flush(context.Background(), w); err != nil {
		t.Fatal(err)
	}
	next := w.at[caller].next
	pages := pub.received()
	if len(pages) < 2 {
		t.Fatalf("pushed %d pages, want the backlog split across several", len(pages))
	}
	last := pages[len(pages)-1]
	if next != last.EventCount || last.NextIndex != last.EventCount {
		t.Fatalf("stopped at %d of %d", next, last.EventCount)
	}
	for i := 1; i < len(pages); i++ {
		if pages[i].Events[0].Index != pages[i-1].NextIndex {
			t.Fatalf("page %d starts at %d, previous ended at %d", i, pages[i].Events[0].Index, pages[i-1].NextIndex)
		}
	}
}

// toolUseLine is Claude calling a tool; toolResultLine is what came back.
func toolUseLine(id, command string) string {
	b, _ := json.Marshal(map[string]any{
		"type": "assistant", "cwd": "/srv/demo", "sessionId": "live-1",
		"message": map[string]any{"role": "assistant", "content": []any{
			map[string]any{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": command}},
		}},
	})
	return string(b)
}

func toolResultLine(id, output string) string {
	b, _ := json.Marshal(map[string]any{
		"type": "user", "cwd": "/srv/demo", "sessionId": "live-1",
		"message": map[string]any{"role": "user", "content": []any{
			map[string]any{"type": "tool_result", "tool_use_id": id, "content": output},
		}},
	})
	return string(b)
}

// An open tool sheet gets its call whole, once as it is watched and again as
// the result lands; a call it doesn't show sends nothing, and a closed sheet
// stops the pushes.
func TestWatchedToolsArePushedWhole(t *testing.T) {
	home, sessions := liveHome(t, userLine("list it"), toolUseLine("toolu_1", "ls"), toolUseLine("toolu_2", "pwd"))
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	metas, _ := sessions.List()
	if len(metas) == 0 {
		t.Fatal("session discovery found nothing in the temporary home")
	}
	events, _ := sessions.Events(metas[0])
	if err := db.Sync(metas[0], events); err != nil {
		t.Fatal(err)
	}
	seeded, _ := db.Messages("claude:live-1", 0, 100)

	pub := &capture{}
	m := newManager(t, sessions, db, pub, &fakeTurns{})
	caller := device.ID("00112233445566778899aabbccddeeff")
	// Watched before the chat is subscribed, as after a reconnect.
	m.WatchTools(caller, "claude:live-1", []string{"toolu_1"})
	if _, err := m.Subscribe(caller, "claude:live-1", seeded.NextIndex, false); err != nil {
		t.Fatal(err)
	}
	defer m.Unsubscribe(caller, "")

	writeClaudeSession(t, home, "live-1", []string{toolResultLine("toolu_2", "/srv"), toolResultLine("toolu_1", "a.txt")})
	testwait.For(t, "the watched call's result", func() bool {
		tools := pub.receivedTools()
		return len(tools) > 0 && tools[len(tools)-1].Output == "a.txt"
	})

	tools := pub.receivedTools()
	for _, tool := range tools {
		if tool.CallID != "toolu_1" {
			t.Fatalf("pushed %+v, want only the watched call", tool)
		}
	}
	got := tools[len(tools)-1]
	if got.ChatID != "claude:live-1" || got.CallID != "toolu_1" || got.Name != "Bash" ||
		got.State != chatwire.StateCompleted || got.Output != "a.txt" || !strings.Contains(string(got.Input), `"ls"`) {
		t.Errorf("pushed %+v", got)
	}
	sent := len(tools)

	m.UnwatchTools(caller, "claude:live-1", []string{"toolu_1"})
	pushed := len(pub.received())
	writeClaudeSession(t, home, "live-1", []string{toolUseLine("toolu_1", "ls again")})
	m.Nudge("claude:live-1")
	testwait.For(t, "the next page", func() bool { return len(pub.received()) > pushed })
	if n := len(pub.receivedTools()); n != sent {
		t.Errorf("a closed sheet still received %d more pushes", n-sent)
	}
}

// Every device watching a chat hears where its agents stand when it
// subscribes, and again whenever any pass syncs a change: a sweep that reads
// an agent's write first must not leave a watcher behind.
func TestWatchedChatsSubagentsArePushedToEveryWatcher(t *testing.T) {
	_, sessions := liveHome(t, userLine("look into it"))
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	metas, _ := sessions.List()
	events, _ := sessions.Events(metas[0])
	if err := db.Sync(metas[0], events); err != nil {
		t.Fatal(err)
	}
	subs := filepath.Join(strings.TrimSuffix(metas[0].Path, ".jsonl"), "subagents")
	if err := os.MkdirAll(subs, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subs, "agent-a9.meta.json"), []byte(`{"agentType":"Explore","toolUseId":"toolu_task"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	transcript := filepath.Join(subs, "agent-a9.jsonl")
	if err := os.WriteFile(transcript, []byte(userLine("Find it.")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	pub := &capture{}
	syncer := chatsync.New(sessions, db, slog.Default())
	m := New(t.Context(), Deps{
		Sessions: sessions, Store: db, Emit: emit.New(pub, func() []device.ID { return nil }, slog.Default()), Turns: &fakeTurns{}, Log: slog.Default(),
		Attention: func(Attention) {},
		Wire:      chatwire.New(nil),
		Children:  syncer,
		Client:    func(device.ID) device.Client { return device.Client{} },
	})
	syncer.OnChildren(m.ChildrenChanged)
	phone, ipad := device.ID("00112233445566778899aabbccddeeff"), device.ID("ffeeddccbbaa99887766554433221100")
	for _, d := range []device.ID{phone, ipad} {
		if _, err := m.Subscribe(d, "claude:live-1", 1, false); err != nil {
			t.Fatal(err)
		}
		defer m.Unsubscribe(d, "")
	}
	testwait.For(t, "each device's subscribe push", func() bool { return len(pub.receivedSubagents()) >= 2 })
	first := pub.receivedSubagents()[0]
	if first.ChatID != "claude:live-1" || len(first.Calls) != 1 || first.Calls[0].CallID != "toolu_task" || first.Calls[0].Agents != 1 {
		t.Fatalf("first push = %+v, want toolu_task with one agent", first)
	}
	before := first.Calls[0].Revision

	f, err := os.OpenFile(transcript, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(userLine("Found it.") + "\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	// The sweep reads the write before either device's own pass does.
	syncer.Once(t.Context())
	testwait.For(t, "both devices told of the write", func() bool {
		told := map[device.ID]bool{}
		for _, p := range pub.receivedSubagentsTo() {
			if len(p.push.Calls) == 1 && p.push.Calls[0].Revision > before {
				told[p.device] = true
			}
		}
		return told[phone] && told[ipad]
	})
}
