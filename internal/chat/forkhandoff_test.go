package chat_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chat"
	"github.com/repogoapp/host/internal/chatsync"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/testhost"
	"github.com/repogoapp/host/internal/testwait"
)

// quoted is a user message in a handoff's note.
var quoted = regexp.MustCompile(`user "(\w+)"`)

// workingAgent keeps a session per file, a line per prompt with its time, and
// copies one as its fork.
type workingAgent struct {
	*fileAgent
	t       *testing.T
	started int
	// note is the messages its last turn's handoff quoted.
	note   string
	forked func(path string) error
	// fails is when Send does: "opening" its session, or "answering" in it.
	fails string
}

// later is a time after everything stamped so far, which is what orders a
// handoff, a fork and a message.
func later(t *testing.T) int64 {
	from := time.Now().UnixMilli()
	testwait.For(t, "the next millisecond", func() bool { return time.Now().UnixMilli() > from })
	return time.Now().UnixMilli()
}

func (a *workingAgent) Send(_ context.Context, req agent.TurnRequest, io agent.TurnIO) (agent.Result, error) {
	a.note = ""
	if req.Handoff != nil {
		var told []string
		for _, m := range quoted.FindAllStringSubmatch(req.Handoff.Text, -1) {
			told = append(told, m[1])
		}
		a.note = strings.Join(told, " ")
	}
	if a.fails == "opening" {
		return agent.Result{}, errors.New("not signed in")
	}
	if req.SessionID == "" {
		a.started++
		req.SessionID = "new" + strconv.Itoa(a.started)
	}
	if err := io.Session(req.SessionID, ""); err != nil {
		return agent.Result{}, err
	}
	if a.fails == "answering" {
		return agent.Result{}, errors.New("CLI startup failed")
	}
	f, err := os.OpenFile(a.path(req.SessionID), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return agent.Result{}, err
	}
	_, err = fmt.Fprintf(f, "%d %s\n", later(a.t), req.Prompt)
	return agent.Result{SessionID: req.SessionID}, errors.Join(err, f.Close())
}

func (a *workingAgent) ParseLine(line []byte) ([]agent.Event, string) {
	at, text, _ := strings.Cut(strings.TrimSpace(string(line)), " ")
	ms, _ := strconv.ParseInt(at, 10, 64)
	return []agent.Event{{Kind: agent.EventUserMessage, Text: text, TurnID: text, At: ms}}, ""
}

func (a *workingAgent) path(id string) string {
	return filepath.Join(a.dir, string(a.kind)+"-"+id)
}

func (a *workingAgent) Fork(_ context.Context, req agent.ForkRequest) (string, error) {
	data, err := os.ReadFile(a.path(req.SessionID))
	if err != nil {
		return "", err
	}
	if req.AfterTurn != "" {
		if a.kind == agent.KindGrok {
			return "", errkind.ErrUnavailable
		}
		end := bytes.Index(data, []byte(" "+req.AfterTurn+"\n"))
		data = data[:end+len(req.AfterTurn)+2]
	}
	a.started++
	id := "copy" + strconv.Itoa(a.started)
	if err := os.WriteFile(a.path(id), data, 0o600); err != nil {
		return "", err
	}
	if a.forked != nil {
		return id, a.forked(a.path(id))
	}
	return id, nil
}

func (a *workingAgent) Delete(m session.Meta) error { return session.RemoveFiles(m) }

type forkHarness struct {
	*chat.Service
	t      *testing.T
	dir    string
	db     *store.Store
	sync   *chatsync.Syncer
	mgr    *agent.Manager
	agents map[agent.Kind]*workingAgent
	deps   chat.Deps
}

// openForks is codex:one, which Codex began with "first".
func openForks(t *testing.T) *forkHarness {
	t.Helper()
	h := &forkHarness{t: t, dir: t.TempDir(), agents: map[agent.Kind]*workingAgent{}, deps: testhost.New(t).ChatDeps}
	for _, k := range []agent.Kind{agent.KindCodex, agent.KindClaude, agent.KindGrok} {
		h.agents[k] = &workingAgent{t: t, fileAgent: &fileAgent{kind: k, dir: h.dir}}
	}
	if err := os.WriteFile(filepath.Join(h.dir, "codex-one"), []byte("1000 first\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.open()
	t.Cleanup(func() { h.settle(); h.db.Close() })
	return h
}

func (h *forkHarness) open() {
	h.t.Helper()
	db, err := store.Open(h.dir)
	if err != nil {
		h.t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	codex, claude, grok := h.agents[agent.KindCodex], h.agents[agent.KindClaude], h.agents[agent.KindGrok]
	sessions := session.NewStore(codex, claude, grok)
	h.db, h.sync = db, chatsync.New(sessions, db, log)
	h.sync.Once(h.t.Context())
	h.mgr = agent.NewManager(log, agent.Hooks{Session: func(agent.TurnStatus) {}, Status: h.sync.ObserveTurn, SaveQueue: db.SaveQueue}, codex, claude, grok)
	h.deps.Cache, h.deps.Sender, h.deps.Sync, h.deps.Transcripts = db, h.mgr, h.sync, sessions
	if h.Service, err = chat.New(h.deps); err != nil {
		h.t.Fatal(err)
	}
}

func (h *forkHarness) settle() {
	h.t.Helper()
	testwait.For(h.t, "settled turn", func() bool { return h.mgr.ActiveChats() == 0 })
}

// rebuild restarts the host with its cache gone.
func (h *forkHarness) rebuild() {
	h.t.Helper()
	h.settle()
	h.db.Close()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(filepath.Join(h.dir, store.CacheFile+suffix)); err != nil && !os.IsNotExist(err) {
			h.t.Fatal(err)
		}
	}
	h.open()
}

func (h *forkHarness) send(id store.ChatID, prompt string, to agent.Kind) {
	h.t.Helper()
	if _, _, err := h.SendPicked(h.t.Context(), id, chat.Turn{Prompt: prompt, Device: "phone"}, false, to, nil, ""); err != nil {
		h.t.Fatal(err)
	}
	h.settle()
	h.sync.Once(h.t.Context())
	// A send marks the chat working, which these files can't settle.
	if _, err := h.db.Interrupt(id, time.Now()); err != nil {
		h.t.Fatal(err)
	}
}

// askInPlan is what the harness's device sends with every fork that waits.
var askInPlan = agent.TurnConfig{PermissionMode: agent.PermissionApprovalRequired, Mode: "plan", ReasoningLevel: "high"}

// asksInPlan checks that a fork still waits with it. effort is empty for one
// that ends on an earlier agent than the chat's.
func (h *forkHarness) asksInPlan(id store.ChatID, effort string) {
	h.t.Helper()
	info, err := h.Info(id)
	if err != nil || info.PermissionMode != string(askInPlan.PermissionMode) || info.Mode != askInPlan.Mode || info.ReasoningLevel != effort {
		h.t.Fatalf("%s waits with %q in %q at %q, %v", id, info.PermissionMode, info.Mode, info.ReasoningLevel, err)
	}
}

func (h *forkHarness) fork(id store.ChatID) store.ChatID { h.t.Helper(); return h.forkAfter(id, "") }

func (h *forkHarness) forkAfter(id store.ChatID, turn string) store.ChatID {
	h.t.Helper()
	later(h.t)
	f, err := h.Fork(h.t.Context(), id, "phone", chat.Turn{Config: askInPlan}, chat.ForkTo{After: turn})
	if err != nil {
		h.t.Fatal(err)
	}
	return f.ChatID
}

// reads checks the chat's messages, "|" for a handoff and "<" for a fork.
func (h *forkHarness) reads(id store.ChatID, want string) {
	h.t.Helper()
	page, err := h.db.Messages(id, 0, 100)
	if err != nil {
		h.t.Fatal(err)
	}
	var got []string
	for i, m := range page.Events {
		if m.Index != i {
			h.t.Fatalf("row %d has index %d", i, m.Index)
		}
		switch {
		case strings.Contains(m.Text, "switch_agent"):
			got = append(got, "|")
		case strings.Contains(m.Text, `"fork"`):
			got = append(got, "<")
		case strings.Contains(m.Text, "missing_history"):
			got = append(got, "?")
		default:
			got = append(got, m.Text)
		}
	}
	if text := strings.Join(got, " "); text != want {
		h.t.Fatalf("%s reads %q, want %q", id, text, want)
	}
}

func (h *forkHarness) lists(want ...store.ChatID) {
	h.t.Helper()
	h.sync.Once(h.t.Context())
	list, err := h.db.Chats(store.ChatQuery{})
	if err != nil {
		h.t.Fatal(err)
	}
	var got []store.ChatID
	for _, c := range list.Chats {
		got = append(got, c.ID)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		h.t.Fatalf("lists %v, want %v", got, want)
	}
}

func (h *forkHarness) forkFiles() []string {
	h.t.Helper()
	found, err := filepath.Glob(filepath.Join(h.dir, store.ForksDir, "*"))
	if err != nil {
		h.t.Fatal(err)
	}
	return found
}

func TestForkOfAHandedOffChat(t *testing.T) {
	h := openForks(t)
	h.send(firstChat, "second", agent.KindClaude)
	h.send(firstChat, "third", "")
	copied := h.fork(firstChat)
	if copied.Kind() != agent.KindClaude || len(h.forkFiles()) != 1 {
		t.Fatalf("forked %s with %v", copied, h.forkFiles())
	}
	h.reads(copied, "first | second third <")
	if info, err := h.Info(copied); err != nil || info.Title != "first" || info.CreatedAt != 1000 || info.Agent != string(agent.KindClaude) {
		t.Fatalf("fork is %+v, %v", info, err)
	}

	h.send(copied, "fourth", "")
	h.send(firstChat, "other", "")
	for range 2 {
		h.reads(copied, "first | second third < fourth")
		h.reads(firstChat, "first | second third other")
		h.lists(firstChat, copied)
		h.rebuild()
	}
}

// A handed-off chat has no one agent file to keep its title in, and neither
// does a fork that started on another agent.
func TestTitleOfAHandedOffChat(t *testing.T) {
	h := openForks(t)
	title := func(id store.ChatID, want string) {
		t.Helper()
		if info, err := h.Info(id); err != nil || info.Title != want {
			t.Fatalf("%s is titled %q, want %q (%v)", id, info.Title, want, err)
		}
	}
	rename := func(id store.ChatID, name string) {
		t.Helper()
		if info, err := h.Update(id, chat.Update{Title: &name}); err != nil || info.Title != name {
			t.Fatalf("renamed %s to %q, %v", id, info.Title, err)
		}
	}
	if err := h.db.SetTitle(firstChat, "Named at the start"); err != nil {
		t.Fatal(err)
	}
	h.send(firstChat, "second", agent.KindClaude)
	forked, _ := h.forkTo(firstChat, agent.KindGrok, "third")
	h.rebuild()
	title(firstChat, "Named at the start")
	title(forked, "Named at the start (fork)")

	rename(firstChat, "Renamed")
	rename(forked, "Renamed fork")
	h.send(firstChat, "fourth", agent.KindCodex)
	for range 2 {
		title(firstChat, "Renamed")
		title(forked, "Renamed fork")
		h.rebuild()
	}
}

// The agent that has the chat was in it before, so its session also holds
// what it did on its first visit.
func TestForkOfAnAgentThatCameBack(t *testing.T) {
	h := openForks(t)
	h.send(firstChat, "second", agent.KindClaude)
	h.send(firstChat, "third", agent.KindCodex)
	copied := h.fork(firstChat)
	for range 2 {
		h.reads(copied, "first | second | third <")
		h.rebuild()
	}
	h.send(copied, "fourth", "")
	h.reads(copied, "first | second | third < fourth")
}

func TestForkIsHandedOffAndForkedAgain(t *testing.T) {
	h := openForks(t)
	h.send(firstChat, "second", agent.KindClaude)
	copied := h.fork(firstChat)
	h.send(copied, "third", agent.KindGrok)
	if note := h.agents[agent.KindGrok].note; note != "first second" {
		t.Fatalf("Grok was told %q", note)
	}
	again := h.fork(copied)
	h.send(again, "fourth", "")
	for range 2 {
		h.reads(copied, "first | second < | third")
		h.reads(again, "first | second < | third < fourth")
		h.lists(firstChat, copied, again)
		h.rebuild()
	}
	head, err := h.db.CurrentSession(again)
	if err != nil {
		t.Fatal(err)
	}
	past, err := h.db.AgentHistory(head, store.HistoryQuery{})
	if err != nil {
		t.Fatal(err)
	}
	var said []string
	for _, r := range past.Rows {
		if r.Kind == string(agent.EventUserMessage) {
			said = append(said, r.Text+":"+string(r.Agent)+":"+strconv.FormatBool(r.Own))
		}
	}
	if got := strings.Join(said, " "); got != "first:codex:false second:claude:false third:grok:false fourth:grok:true" &&
		got != "first:codex:false second:claude:false third:grok:true fourth:grok:true" {
		t.Fatalf("history is %q", got)
	}
}

// forkTo forks into another agent and answers what that agent was told.
func (h *forkHarness) forkTo(id store.ChatID, to agent.Kind, prompt string) (store.ChatID, string) {
	h.t.Helper()
	later(h.t)
	f, err := h.Fork(h.t.Context(), id, "phone", chat.Turn{Prompt: prompt, Device: "phone"}, chat.ForkTo{Agent: to})
	if err != nil || f.SendErr != nil {
		h.t.Fatal(err, f.SendErr)
	}
	h.settle()
	h.sync.Once(h.t.Context())
	if _, err := h.db.Interrupt(f.ChatID, time.Now()); err != nil {
		h.t.Fatal(err)
	}
	return f.ChatID, h.agents[to].note
}

func (h *forkHarness) sessions() string {
	h.t.Helper()
	var out []string
	for _, k := range []string{"claude", "codex", "grok"} {
		found, err := filepath.Glob(filepath.Join(h.dir, k+"-*"))
		if err != nil {
			h.t.Fatal(err)
		}
		for _, p := range found {
			out = append(out, filepath.Base(p))
		}
	}
	return strings.Join(out, " ")
}

// An agent that was never in the chat starts afresh, told all of it, and no
// other agent's session is copied for it.
func TestForkToANewAgent(t *testing.T) {
	h := openForks(t)
	copied, note := h.forkTo(firstChat, agent.KindGrok, "third")
	if note != "first" || h.sessions() != "codex-one grok-new1" {
		t.Fatalf("told %q, with %s", note, h.sessions())
	}
	h.reads(copied, "first < | third")

	h.send(firstChat, "second", agent.KindClaude)
	other, note := h.forkTo(firstChat, agent.KindGrok, "fourth")
	if note != "first second" {
		t.Fatalf("told %q", note)
	}
	h.send(other, "fifth", "")
	if info, err := h.Info(other); err != nil || info.Title != "first (fork)" || info.Agent != string(agent.KindGrok) || info.CreatedAt != 1000 {
		t.Fatalf("fork is %+v, %v", info, err)
	}
	for range 2 {
		h.reads(copied, "first < | third")
		h.reads(other, "first | second < | fourth fifth")
		h.reads(firstChat, "first | second")
		h.lists(firstChat, copied, other)
		h.rebuild()
	}
	if err := h.Delete(other); err != nil {
		t.Fatal(err)
	}
	h.lists(firstChat, copied)
	if len(h.forkFiles()) != 1 || strings.Contains(h.sessions(), "grok-new2") {
		t.Fatalf("left %v and %s", h.forkFiles(), h.sessions())
	}
}

// An agent that left goes on from a copy of its own session, told only what
// it missed.
func TestForkToAReturningAgent(t *testing.T) {
	h := openForks(t)
	h.send(firstChat, "second", agent.KindClaude)
	h.send(firstChat, "third", agent.KindGrok)
	copied, note := h.forkTo(firstChat, agent.KindClaude, "fourth")
	if note != "third" {
		t.Fatalf("Claude was told %q", note)
	}
	head, err := h.db.CurrentSession(copied)
	if err != nil || !strings.HasPrefix(head.SessionID(), "copy") {
		t.Fatalf("on %s, %v", head, err)
	}
	past, err := h.db.AgentHistory(head, store.HistoryQuery{Handoff: true})
	if err != nil || past.PreviousStart != 2 || past.PreviousEnd != 3 || past.Floor != 4 || len(past.Rows) == 0 || past.Rows[0].Text != "third" {
		t.Fatalf("Claude looks up %+v, %v", past, err)
	}
	h.send(copied, "fifth", "")
	h.send(copied, "sixth", agent.KindCodex)
	// The copy is this chat's own now, so Claude can return to it here.
	h.send(copied, "seventh", agent.KindClaude)
	if note := h.agents[agent.KindClaude].note; note != "sixth" {
		t.Fatalf("Claude was told %q", note)
	}
	for range 2 {
		h.reads(copied, "first | second | third < | fourth fifth | sixth | seventh")
		h.reads(firstChat, "first | second | third")
		h.lists(firstChat, copied)
		h.rebuild()
	}
	again, note := h.forkTo(copied, agent.KindCodex, "eighth")
	if note != "seventh" {
		t.Fatalf("Codex was told %q", note)
	}
	h.reads(again, "first | second | third < | fourth fifth | sixth | seventh < | eighth")
}

// A returning agent whose session can't be used starts afresh instead, and
// the copy that didn't work is gone.
func TestForkToAReturningAgentThatCannotGoOn(t *testing.T) {
	for name, spoil := range map[string]func(h *forkHarness, claude *workingAgent){
		"continued outside": func(h *forkHarness, claude *workingAgent) {
			if err := os.WriteFile(claude.path("new1"), []byte("1000 elsewhere\n"), 0o600); err != nil {
				h.t.Fatal(err)
			}
		},
		"can't fork": func(_ *forkHarness, claude *workingAgent) {
			claude.forked = func(path string) error { return errors.Join(errkind.ErrUnavailable, os.Remove(path)) }
		},
		"copied wrong": func(_ *forkHarness, claude *workingAgent) {
			claude.forked = func(path string) error { return os.WriteFile(path, []byte("1000 unrelated\n"), 0o600) }
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := openForks(t)
			h.send(firstChat, "second", agent.KindClaude)
			h.send(firstChat, "third", agent.KindGrok)
			spoil(h, h.agents[agent.KindClaude])
			copied, note := h.forkTo(firstChat, agent.KindClaude, "fourth")
			if note != "first second third" {
				t.Fatalf("Claude was told %q", note)
			}
			h.reads(copied, "first | second | third < | fourth")
			h.lists(firstChat, copied)
			if strings.Contains(h.sessions(), "copy") {
				t.Fatalf("left %s", h.sessions())
			}
		})
	}
}

// The chat's own agent starts afresh when its CLI can't fork, once there is a
// message to carry the note. Until then the fork waits for one.
func TestForkWhenTheAgentCannotFork(t *testing.T) {
	h := openForks(t)
	h.agents[agent.KindCodex].forked = func(path string) error { return errors.Join(errkind.ErrUnavailable, os.Remove(path)) }
	waiting := h.fork(firstChat)
	copied, note := h.forkTo(firstChat, agent.KindCodex, "second")
	if note != "first" {
		t.Fatalf("Codex was told %q", note)
	}
	h.rebuild()
	h.reads(copied, "first < | second")
	h.reads(waiting, "first <")
	h.reads(firstChat, "first")
}

// An agent that never opens leaves no chat, and one that opens and fails
// leaves a chat whose next message tells it everything again.
func TestForkToAnAgentThatFails(t *testing.T) {
	h := openForks(t)
	h.send(firstChat, "second", agent.KindClaude)
	grok := h.agents[agent.KindGrok]
	grok.fails = "opening"
	turn := chat.Turn{Prompt: "third", Device: "phone"}
	if f, err := h.Fork(t.Context(), firstChat, "phone", turn, chat.ForkTo{Agent: agent.KindGrok}); err == nil {
		t.Fatalf("forked %+v", f)
	}
	h.lists(firstChat)
	if left := h.forkFiles(); len(left) != 0 {
		t.Fatalf("left %v", left)
	}

	grok.fails = "answering"
	f, err := h.Fork(t.Context(), firstChat, "phone", turn, chat.ForkTo{Agent: agent.KindGrok})
	if err != nil {
		t.Fatal(err)
	}
	h.rebuild()
	grok.fails = ""
	h.send(f.ChatID, "again", "")
	if grok.note != "first second" {
		t.Fatalf("Grok was told %q", grok.note)
	}
	h.reads(f.ChatID, "first | second < | again")
	h.lists(firstChat, f.ChatID)
}

// longChat is firstChat after every agent had it, Codex twice. Its turns are
// named as its messages are, past the first visit with the visit's number.
func longChat(t *testing.T) *forkHarness {
	h := openForks(t)
	h.send(firstChat, "second", "")
	h.send(firstChat, "third", agent.KindClaude)
	h.send(firstChat, "fourth", "")
	h.send(firstChat, "fifth", agent.KindCodex)
	h.send(firstChat, "sixth", agent.KindGrok)
	h.send(firstChat, "seventh", "")
	return h
}

const longText = "first second | third fourth | fifth | sixth seventh"

// A fork after any reply has the chat up to there, and its agent goes on
// remembering just that.
func TestForkAfterAReply(t *testing.T) {
	h := longChat(t)
	forks := map[store.ChatID]string{}
	for _, c := range []struct {
		turn, reads string
		agent       agent.Kind
		// told is what the agent hears with its next message, when its own
		// session couldn't be copied.
		told string
	}{
		{"first", "first <", agent.KindCodex, ""},
		{"second", "first second <", agent.KindCodex, ""},
		{"1:third", "first second | third <", agent.KindClaude, ""},
		{"1:fourth", "first second | third fourth <", agent.KindClaude, ""},
		{"2:fifth", "first second | third fourth | fifth <", agent.KindCodex, ""},
		{"3:sixth", "first second | third fourth | fifth | sixth <", agent.KindGrok, "first second third fourth fifth sixth"},
		{"3:seventh", longText + " <", agent.KindGrok, ""},
	} {
		id := h.forkAfter(firstChat, c.turn)
		h.reads(id, c.reads)
		if info, err := h.Info(id); err != nil || info.Agent != string(c.agent) || info.Status.Active() {
			t.Fatalf("after %s: %+v, %v", c.turn, info, err)
		}
		effort := ""
		if c.agent == agent.KindGrok {
			effort = askInPlan.ReasoningLevel
		}
		h.asksInPlan(id, effort)
		h.send(id, "next", "")
		if note := h.agents[c.agent].note; note != c.told {
			t.Fatalf("after %s %s was told %q", c.turn, c.agent, note)
		}
		forks[id] = c.reads + " next"
		if c.told != "" {
			forks[id] = c.reads + " | next"
		}
	}
	for range 2 {
		h.reads(firstChat, longText)
		all := []store.ChatID{firstChat}
		for id, text := range forks {
			h.reads(id, text)
			all = append(all, id)
		}
		h.lists(all...)
		h.rebuild()
	}
	if _, err := h.Fork(t.Context(), firstChat, "phone", chat.Turn{}, chat.ForkTo{After: "gone"}); !errors.Is(err, errkind.ErrInvalid) {
		t.Fatalf("fork after an unknown turn: %v", err)
	}
}

// A message can take such a fork to any agent, which goes on from its own
// session only when nothing past the reply is in it.
func TestForkAfterAReplyToAnotherAgent(t *testing.T) {
	h := longChat(t)
	for _, c := range []struct {
		turn  string
		to    agent.Kind
		told  string
		reads string
	}{
		{"1:third", agent.KindGrok, "first second third", "first second | third < | next"},
		{"1:third", agent.KindCodex, "first second third", "first second | third < | next"},
		{"3:sixth", agent.KindCodex, "sixth", "first second | third fourth | fifth | sixth < | next"},
		{"3:sixth", agent.KindClaude, "fifth sixth", "first second | third fourth | fifth | sixth < | next"},
	} {
		later(t)
		f, err := h.Fork(t.Context(), firstChat, "phone", chat.Turn{Prompt: "next", Device: "phone"}, chat.ForkTo{Agent: c.to, After: c.turn})
		if err != nil || f.SendErr != nil {
			t.Fatal(err, f.SendErr)
		}
		h.settle()
		h.sync.Once(t.Context())
		if note := h.agents[c.to].note; note != c.told {
			t.Errorf("after %s %s was told %q, want %q", c.turn, c.to, note, c.told)
		}
		h.reads(f.ChatID, c.reads)
	}
	h.reads(firstChat, longText)
}

// A fork is forked again on either side of where it began, and keeps that
// divider only when it is before the reply.
func TestForkAfterAReplyInAFork(t *testing.T) {
	h := openForks(t)
	h.send(firstChat, "second", agent.KindClaude)
	copied := h.fork(firstChat)
	h.send(copied, "third", "")
	h.send(copied, "fourth", "")
	for turn, want := range map[string]string{
		"first": "first <", "second": "first | second <", "third": "first | second < third <", "fourth": "first | second < third fourth <",
	} {
		again := h.forkAfter(copied, turn)
		h.reads(again, want)
		h.rebuild()
		h.reads(again, want)
		h.reads(copied, "first | second < third fourth")
	}
}

// Another chat's session opening in the folder doesn't hide a fork made there.
func TestForkWhileAnotherSessionOpens(t *testing.T) {
	h := longChat(t)
	defer h.sync.HoldDiscovery(agent.KindCodex, "/srv/demo")()
	h.reads(h.forkAfter(firstChat, "first"), "first <")
	h.reads(h.forkAfter(firstChat, "2:fifth"), "first second | third fourth | fifth <")
}

// A copy that ends anywhere but at the reply isn't used.
func TestForkAfterAReplyCopiedWrong(t *testing.T) {
	h := longChat(t)
	h.agents[agent.KindClaude].forked = func(path string) error {
		return os.WriteFile(path, []byte("1000 third\n1001 fourth\n"), 0o600)
	}
	copied := h.forkAfter(firstChat, "1:third")
	h.reads(copied, "first second | third <")
	h.lists(firstChat, copied)
	if strings.Contains(h.sessions(), "copy") {
		t.Fatalf("left %s", h.sessions())
	}
}

// A fork no agent has started is kept like any chat, and starts with its
// first message, whichever agent gets it.
func TestForkWaitsForItsFirstMessage(t *testing.T) {
	h := longChat(t)
	const text = "first second | third fourth | fifth | sixth <"
	same, other, renamed, gone := h.forkAfter(firstChat, "3:sixth"), h.forkAfter(firstChat, "3:sixth"), h.forkAfter(firstChat, "3:sixth"), h.forkAfter(firstChat, "3:sixth")
	name := "Another way"
	if _, err := h.Update(renamed, chat.Update{Title: &name}); err != nil {
		t.Fatal(err)
	}
	if err := h.Delete(gone); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Send(same, chat.Turn{Prompt: "outside"}); !errors.Is(err, errkind.ErrUnavailable) {
		t.Fatalf("a send that can't pick an agent: %v", err)
	}
	check := func() {
		t.Helper()
		h.lists(firstChat, same, other, renamed)
		for id, title := range map[store.ChatID]string{same: "first (fork)", other: "first (fork)", renamed: name} {
			h.reads(id, text)
			if info, err := h.Info(id); err != nil || info.Title != title || info.Agent != string(agent.KindGrok) || info.CWD != "/srv/demo" {
				t.Fatalf("%s is %+v, %v", id, info, err)
			}
			h.asksInPlan(id, askInPlan.ReasoningLevel)
		}
	}
	check()
	h.db.Close()
	h.open()
	check()
	h.rebuild()
	check()

	again := h.fork(renamed)
	h.reads(again, text+" <")
	h.send(same, "next", "")
	h.send(other, "next", agent.KindCodex)
	h.reads(same, text+" | next")
	h.reads(other, text+" | next")
	for _, k := range []agent.Kind{agent.KindGrok, agent.KindCodex} {
		if note := h.agents[k].note; note != "first second third fourth fifth sixth" {
			t.Fatalf("%s was told %q", k, note)
		}
	}
	if len(h.forkFiles()) != 4 {
		t.Fatalf("files %v", h.forkFiles())
	}
}

// Without its file nothing is left of such a fork once the cache is rebuilt.
func TestWaitingForkWithoutItsFile(t *testing.T) {
	h := longChat(t)
	h.forkAfter(firstChat, "3:sixth")
	for _, path := range h.forkFiles() {
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
	}
	h.rebuild()
	h.lists(firstChat)
}

func TestDeleteAHandedOffForkOrItsOriginal(t *testing.T) {
	h := openForks(t)
	h.send(firstChat, "second", agent.KindClaude)
	copied := h.fork(firstChat)
	if err := h.Delete(firstChat); err != nil {
		t.Fatal(err)
	}
	h.lists(copied)
	h.rebuild()
	h.reads(copied, "first | second <")
	if err := h.Delete(copied); err != nil {
		t.Fatal(err)
	}
	h.lists()
	if left := h.forkFiles(); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
}

// A fork that was handed off loses its file with its last session.
func TestDeleteAForkThatWasHandedOff(t *testing.T) {
	h := openForks(t)
	h.send(firstChat, "second", agent.KindClaude)
	copied := h.fork(firstChat)
	h.send(copied, "third", agent.KindGrok)
	if err := h.Delete(copied); err != nil {
		t.Fatal(err)
	}
	h.lists(firstChat)
	if left := h.forkFiles(); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
	h.reads(firstChat, "first | second")
}

// Without its file a fork keeps the history the cache has and still grows,
// and says so when the cache has none.
func TestForkWithoutItsFile(t *testing.T) {
	for _, name := range []string{"gone", "damaged"} {
		t.Run(name, func(t *testing.T) {
			h := openForks(t)
			h.send(firstChat, "second", agent.KindClaude)
			copied := h.fork(firstChat)
			h.settle()
			h.db.Close()
			file := h.forkFiles()[0]
			whole, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if name == "gone" {
				err = os.Remove(file)
			} else {
				err = os.WriteFile(file, whole[:len(whole)/2], 0o600)
			}
			if err != nil {
				t.Fatal(err)
			}
			h.open()
			h.send(copied, "third", "")
			h.reads(copied, "first | second < third")
			h.rebuild()
			h.reads(copied, "? second < third")
			if _, err := h.db.AgentHistory(copied, store.HistoryQuery{}); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, whole, 0o600); err != nil {
				t.Fatal(err)
			}
			h.rebuild()
			h.reads(copied, "first | second < third")
		})
	}
}

// A sweep during the copy must not list it as a chat with no past, and a copy
// that isn't the same session leaves nothing behind.
func TestForkWhileItsSessionIsCopied(t *testing.T) {
	h := openForks(t)
	h.send(firstChat, "second", agent.KindClaude)
	claude := h.agents[agent.KindClaude]
	claude.forked = func(string) error { h.lists(firstChat); return nil }
	copied := h.fork(firstChat)
	h.reads(copied, "first | second <")

	h.send(firstChat, "third", agent.KindCodex)
	h.send(firstChat, "fourth", agent.KindClaude)
	claude.forked = func(path string) error { return os.WriteFile(path, []byte("1000 unrelated\n"), 0o600) }
	if _, err := h.Fork(t.Context(), firstChat, "phone", chat.Turn{}, chat.ForkTo{}); !errors.Is(err, store.ErrBoundary) {
		t.Fatalf("fork of a session that changed: %v", err)
	}
	h.lists(firstChat, copied)
	if left := h.forkFiles(); len(left) != 1 {
		t.Fatalf("left %v", left)
	}
}
