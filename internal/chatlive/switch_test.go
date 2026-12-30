package chatlive

import (
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/chatsync"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/notify"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/testwait"
)

type transcript struct {
	kind agent.Kind
	file string
}

func (p transcript) Kind() agent.Kind { return p.kind }
func (p transcript) List() ([]session.Meta, error) {
	stat, err := os.Stat(p.file)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []session.Meta{{Agent: p.kind, ID: "shared", Cwd: "/srv/demo", Path: p.file, UpdatedAt: stat.ModTime(), SizeBytes: stat.Size()}}, nil
}
func (p transcript) ParseLine(line []byte) ([]agent.Event, string) {
	return []agent.Event{{Kind: agent.EventUserMessage, Text: strings.TrimSpace(string(line))}}, ""
}
func (p transcript) write(t *testing.T, body string) {
	t.Helper()
	if err := os.WriteFile(p.file, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestSwitchKeepsBothDevicesOnOneWatch(t *testing.T) {
	dir := t.TempDir()
	a := transcript{agent.KindClaude, filepath.Join(dir, "a")}
	b := transcript{agent.KindCodex, filepath.Join(dir, "b")}
	a.write(t, "original\n")
	sessions := session.NewStore(a, b)
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	syncer := chatsync.New(sessions, db, slog.New(slog.DiscardHandler))
	syncer.Once(t.Context())
	const alias store.ChatID = "claude:shared"
	id, err := db.ResolveChatID(alias)
	if err != nil {
		t.Fatal(err)
	}
	pub := &capture{}
	m := newManager(t, sessions, db, pub, &fakeTurns{})
	db.Notify(func(c store.Change) {
		if c.Switched != "" {
			m.Rebind(c.Switched)
		}
	})
	for _, d := range []device.ID{phone, tablet} {
		if _, err := m.Open(d, alias, nil, 40, false); err != nil {
			t.Fatal(err)
		}
		defer m.Unsubscribe(d, "")
	}
	b.write(t, "new prompt\n")
	metas, _ := sessions.List()
	src := map[store.ChatID]store.Entry{}
	for _, meta := range metas {
		events, err := sessions.Events(meta)
		if err != nil {
			t.Fatal(err)
		}
		src[store.ChatID(agent.ChatID(meta.Agent, meta.ID))] = store.Entry{Meta: meta, Events: events}
	}
	if err := db.CommitSwitch(id, chatswitch.Head{Agent: a.kind}, "codex:shared", time.Now(), src, nil); err != nil {
		t.Fatal(err)
	}
	for _, d := range []device.ID{phone, tablet} {
		testwait.For(t, "divider and prompt", func() bool { return len(rowsTo(pub, d)) >= 2 })
	}
	a.write(t, "original\noutside\n")
	b.write(t, "new prompt\nnext\n")
	m.Nudge(alias)
	for _, d := range []device.ID{phone, tablet} {
		testwait.For(t, "active file append", func() bool { return len(rowsTo(pub, d)) >= 3 })
		if rows := rowsTo(pub, d); !slices.Equal(rows, []int{1, 2, 3}) {
			t.Fatalf("pushed %v", rows)
		}
		for _, page := range pub.receivedBy(d) {
			if page.ChatID != alias {
				t.Fatal(page.ChatID)
			}
			for _, event := range page.Events {
				if event.Text == "outside" || (event.Index == 1 && (event.Event == nil || event.Event.Type != store.ChatEventSwitch)) {
					t.Fatal(event)
				}
			}
		}
	}
	syncer.Once(t.Context())
	if n := syncer.Once(t.Context()); n != 0 {
		t.Fatalf("unchanged sweep rewrote %d chats", n)
	}
	list, err := db.Chats(store.ChatQuery{})
	if err != nil || len(list.Chats) != 1 || list.Chats[0].ID != alias {
		t.Fatalf("drawer: %+v, %v", list, err)
	}
	for term, want := range map[string]int{"next": 1, "outside": 0} {
		got, err := db.Chats(store.ChatQuery{Search: term})
		if err != nil || len(got.Chats) != want {
			t.Fatalf("search %s: %+v %v", term, got, err)
		}
	}
	page, err := db.Messages(alias, 0, 10)
	if err != nil || len(page.Events) != 4 || page.Events[3].Text != "next" {
		t.Fatalf("history: %+v, %v", page, err)
	}
	m.mu.Lock()
	watches := len(m.watches)
	m.mu.Unlock()
	if watches != 1 {
		t.Fatalf("watches: %d", watches)
	}
}

func TestSwitchRoutesTerminalFramesAndAttentionAfterReopen(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { db.Close() }()
	const alias, target store.ChatID = "claude:s1", "codex:s2"
	a := store.Entry{Meta: session.Meta{Agent: alias.Kind(), ID: alias.SessionID(), Cwd: "/srv/demo", UpdatedAt: time.Now()}, Events: []agent.Event{{Kind: agent.EventUserMessage, Text: "before"}}}
	b := store.Entry{Meta: session.Meta{Agent: target.Kind(), ID: target.SessionID(), Cwd: "/srv/demo", UpdatedAt: time.Now()}}
	if err := db.SyncBatch([]store.Entry{a}); err != nil {
		t.Fatal(err)
	}
	assigned, err := db.ResolveChatID(alias)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.CommitSwitch(assigned, chatswitch.Head{Agent: alias.Kind()}, target, time.Now(), map[store.ChatID]store.Entry{alias: a, target: b}, nil); err != nil {
		t.Fatal(err)
	}
	check := func() {
		cap, sink := &streamCapture{}, &attentionSink{}
		m := newManager(t, session.NewStore(), db, cap, &fakeTurns{})
		m.onAttention = sink.add
		m.emit.Join(phone, chatRoom(alias))
		m.Display(frame("old", 0, true, "outside"))
		n := notify.Notice{Agent: alias.Kind(), SessionID: alias.SessionID(), Origin: notify.OriginCLI, PromptID: "p1", Event: "PermissionRequest", ToolName: "Bash", ToolUseID: "old"}
		m.observeNotice(n)
		if len(cap.all()) != 0 || len(sink.all()) != 0 {
			t.Fatal("closed terminal reached live room")
		}
		f := frame("fresh", 0, true, "active")
		f.Agent, f.SessionID = target.Kind(), target.SessionID()
		m.Display(f)
		if got := cap.last(); got.Text != "active" || got.ChatID != string(alias) {
			t.Fatalf("active terminal frame: %+v", got)
		}
		m.pushApproval(alias, "current", &agent.Approval{CallID: "new"})
		m.pushApproval(alias, "old", nil)
		current, ok := m.emit.Join(phone, chatRoom(alias)).State[Approval{}.StateKey()].(Approval)
		if !ok || current.TurnID != "current" {
			t.Fatal("stale clear replaced the active approval")
		}
	}
	check()
	db.Close()
	reopened, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	db = reopened
	check()
}

// folding is a transcript whose "result" lines all answer one call, a later
// one replacing the first, as a background agent's report does.
type folding struct{ transcript }

func (p folding) ParseLine(line []byte) ([]agent.Event, string) {
	if text, ok := strings.CutPrefix(strings.TrimSpace(string(line)), "result "); ok {
		return []agent.Event{{Kind: agent.EventToolResult, Tool: &agent.ToolCall{CallID: "call", Output: text}}}, ""
	}
	return p.transcript.ParseLine(line)
}

func (folding) Normalize(events []agent.Event) []agent.Event {
	var out []agent.Event
	first := -1
	for _, e := range events {
		if e.Kind == agent.EventToolResult {
			if first >= 0 {
				out[first].Tool = e.Tool
				continue
			}
			first = len(out)
		}
		out = append(out, e)
	}
	return out
}

// An open chat that came back to a session keeps receiving rows when a report
// on work from its earlier visit lands in the file.
func TestLateReportReachesAnOpenChat(t *testing.T) {
	dir := t.TempDir()
	a := folding{transcript{agent.KindClaude, filepath.Join(dir, "a")}}
	b := transcript{agent.KindCodex, filepath.Join(dir, "b")}
	a.write(t, "original\nresult launched\n")
	sessions := session.NewStore(a, b)
	db, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	chatsync.New(sessions, db, slog.New(slog.DiscardHandler)).Once(t.Context())
	const alias store.ChatID = "claude:shared"
	id, err := db.ResolveChatID(alias)
	if err != nil {
		t.Fatal(err)
	}
	b.write(t, "other agent\n")
	metas, _ := sessions.List()
	src := map[store.ChatID]store.Entry{}
	for _, meta := range metas {
		events, err := sessions.Events(meta)
		if err != nil {
			t.Fatal(err)
		}
		src[store.ChatID(agent.ChatID(meta.Agent, meta.ID))] = store.Entry{Meta: meta, Events: events}
	}
	if err := db.CommitSwitch(id, chatswitch.Head{Agent: a.kind}, "codex:shared", time.Now(), src, nil); err != nil {
		t.Fatal(err)
	}
	back := &store.SwitchAttempt{Key: store.SwitchKey{Scope: "phone", Key: "back", Hash: []byte("hash")}, TurnID: "back", Resume: true}
	if err := db.CommitSwitch(id, chatswitch.Head{Agent: b.kind, Position: 1}, alias, time.Now(), src, back); err != nil {
		t.Fatal(err)
	}
	pub := &capture{}
	m := newManager(t, sessions, db, pub, &fakeTurns{})
	if _, err := m.Open(phone, alias, nil, 40, false); err != nil {
		t.Fatal(err)
	}
	defer m.Unsubscribe(phone, "")
	a.write(t, "original\nresult launched\nresult reported\nback again\n")
	m.Nudge(alias)
	testwait.For(t, "the row after the report", func() bool {
		for _, page := range pub.receivedBy(phone) {
			for _, e := range page.Events {
				if e.Text == "back again" {
					return true
				}
			}
		}
		return false
	})
}
