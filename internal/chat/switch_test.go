package chat_test

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chat"
	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/chatsync"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/idempotency"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/testhost"
	"github.com/repogoapp/host/internal/testwait"
)

const firstChat store.ChatID = "codex:one"

type fileAgent struct {
	kind    agent.Kind
	dir     string
	calls   atomic.Int32
	start   func(agent.TurnRequest) error
	freshID string
}

func (a *fileAgent) Kind() agent.Kind { return a.kind }
func (a *fileAgent) Available() error { return nil }
func (a *fileAgent) List() ([]session.Meta, error) {
	paths, err := filepath.Glob(filepath.Join(a.dir, string(a.kind)+"-*"))
	var out []session.Meta
	for _, p := range paths {
		f, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		out = append(out, session.Meta{Agent: a.kind, ID: strings.TrimPrefix(f.Name(), string(a.kind)+"-"), Cwd: "/srv/demo", Path: p, SizeBytes: f.Size(), UpdatedAt: f.ModTime()})
	}
	return out, err
}
func (a *fileAgent) ParseLine(line []byte) ([]agent.Event, string) {
	return []agent.Event{{Kind: agent.EventUserMessage, Text: strings.TrimSpace(string(line))}}, ""
}
func (a *fileAgent) Send(_ context.Context, req agent.TurnRequest, io agent.TurnIO) (agent.Result, error) {
	if req.SessionID != "" {
		if a.kind != firstChat.Kind() || req.SessionID != firstChat.SessionID() || req.ChatID != string(firstChat) {
			return agent.Result{}, errors.New("unexpected resume")
		}
		if err := io.Session(req.SessionID, ""); err != nil {
			return agent.Result{}, err
		}
		f, err := os.OpenFile(filepath.Join(a.dir, "codex-one"), os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return agent.Result{}, err
		}
		defer f.Close()
		_, err = f.WriteString(req.Prompt + "\n")
		return agent.Result{SessionID: req.SessionID}, err
	}
	a.calls.Add(1)
	if req.ChatID == string(firstChat) || req.Cwd != "/srv/demo" || req.Device != "phone" || req.Prompt != "continue" {
		return agent.Result{}, errors.New("wrong routing")
	}
	req.SessionID = a.freshID
	if req.SessionID == "" {
		req.SessionID = "chosen"
	}
	if err := io.Session(req.SessionID, ""); err != nil {
		return agent.Result{}, err
	}
	if err := a.start(req); err != nil {
		return agent.Result{}, err
	}
	return agent.Result{SessionID: req.SessionID}, nil
}

type switchHarness struct {
	*chat.Service
	deps     chat.Deps
	target   *fileAgent
	assigned store.ChatID
	dir      string
	mgr      *agent.Manager
	// source runs the first agent, when a test needs more than a fileAgent.
	source func(*fileAgent) fileProvider
	// to runs the agent switched to, in place of target.
	to fileProvider
}

type fileProvider interface {
	agent.Adapter
	session.Provider
}

func openSwitch(t *testing.T) *switchHarness {
	t.Helper()
	d := testhost.New(t).ChatDeps
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "codex-one"), []byte("first\n"), 0600); err != nil {
		t.Fatal(err)
	}
	h := &switchHarness{dir: dir, deps: d, target: &fileAgent{kind: agent.KindClaude, dir: dir}}
	h.reopen(t)
	h.assigned, _ = h.deps.Cache.ResolveChatID(firstChat)
	if h.assigned == "" {
		t.Fatal("missing original chat")
	}
	t.Cleanup(func() { h.deps.Cache.Close() })
	return h
}
func (h *switchHarness) reopen(t *testing.T) {
	t.Helper()
	if h.mgr != nil {
		testwait.For(t, "settled turn", func() bool { return h.mgr.ActiveChats() == 0 })
		h.deps.Cache.Close()
	}
	db, err := store.Open(h.dir)
	if err != nil {
		t.Fatal(err)
	}
	var a fileProvider = &fileAgent{kind: agent.KindCodex, dir: h.dir}
	if h.source != nil {
		a = h.source(a.(*fileAgent))
	}
	var to fileProvider = h.target
	if h.to != nil {
		to = h.to
	}
	log := slog.New(slog.DiscardHandler)
	sessions := session.NewStore(a, to)
	syncer := chatsync.New(sessions, db, log)
	syncer.Once(t.Context())
	h.mgr = agent.NewManager(log, agent.Hooks{Session: func(agent.TurnStatus) {}, Status: syncer.ObserveTurn, SaveQueue: db.SaveQueue,
		HookAlias: func(native string) string { return string(db.HookAlias(store.ChatID(native))) },
		Open: func(ctx context.Context, turnID string, req agent.TurnRequest) error {
			return h.OpenQueued(ctx, turnID, req)
		}}, a, to)
	h.deps.Cache, h.deps.Sender, h.deps.Sync, h.deps.Transcripts = db, h.mgr, syncer, sessions
	h.Service, err = chat.New(h.deps)
	if err != nil {
		t.Fatal(err)
	}
}
func (h *switchHarness) change(ctx context.Context, id store.ChatID, key, prompt string) (store.SwitchReceipt, error) {
	return h.SwitchAgent(ctx, id, chatswitch.Head{Agent: firstChat.Kind()}, h.target.Kind(), key, chat.Turn{Prompt: prompt, Device: "phone"})
}

func TestSwitchReservesBeforeDiscoveryAndReplaysAfterRestart(t *testing.T) {
	h := openSwitch(t)
	h.target.start = func(req agent.TurnRequest) error {
		id, err := h.deps.Cache.CurrentSession(h.assigned)
		if err != nil || id.SessionID() != req.SessionID {
			return errors.New("destination not reserved")
		}
		if err := os.WriteFile(filepath.Join(h.dir, "claude-"+req.SessionID), []byte(req.Prompt+"\n"), 0600); err != nil {
			return err
		}
		h.deps.Sync.Once(t.Context())
		return nil
	}
	type answer struct {
		r   store.SwitchReceipt
		err error
	}
	answers := make(chan answer, 2)
	for _, id := range []store.ChatID{firstChat, h.assigned} {
		go func() { r, err := h.change(t.Context(), id, "retry", "continue"); answers <- answer{r, err} }()
	}
	a, b := <-answers, <-answers
	if a.err != nil || b.err != nil || a.r != b.r || a.r.ChatID != h.assigned || a.r.Position != 1 || a.r.Delivery != store.SwitchAccepted {
		t.Fatalf("switch: %+v %+v", a, b)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	st, _, err := h.mgr.Wait(ctx, a.r.TurnID)
	if err != nil || st.State != agent.StateDone || st.ChatID != string(firstChat) || st.Agent != h.target.Kind() {
		t.Fatalf("turn %+v %v", st, err)
	}
	h.reopen(t)
	replay, err := h.change(ctx, firstChat, "retry", "continue")
	if err != nil || replay != a.r || h.target.calls.Load() != 1 {
		t.Fatalf("replay %+v %v", replay, err)
	}
	if _, err := h.change(ctx, h.assigned, "retry", "changed"); !errors.Is(err, idempotency.ErrReused) {
		t.Fatalf("key reused: %v", err)
	}
	if _, err := h.change(ctx, h.assigned, "other", "continue"); !errors.Is(err, chatswitch.ErrStale) {
		t.Fatalf("stale: %v", err)
	}
	if _, err := h.Send(firstChat, chat.Turn{Prompt: "internal caller without a device"}); !errors.Is(err, errkind.ErrUnavailable) {
		t.Fatalf("unscoped send: %v", err)
	}
	list, err := h.deps.Cache.Chats(store.ChatQuery{})
	if err != nil || len(list.Chats) != 1 || list.Chats[0].ID != firstChat {
		t.Fatalf("drawer: %+v %v", list, err)
	}
	page, err := h.deps.Cache.Messages(firstChat, 0, 20)
	if err != nil || len(page.Events) != 3 || page.Events[0].Text != "first" || !strings.Contains(page.Events[1].Text, "switch_agent") || page.Events[2].Text != "continue" {
		t.Fatalf("page: %+v %v", page, err)
	}
}

// A process exit skips the caller's final save. Running the cut on a
// separate stack lets the test reopen the store at those exact boundaries.
type cutSender struct {
	chat.Sender
	reject bool
}

func (cutSender) Delegating(agent.Kind, string) bool { return false }

func (s cutSender) SendSwitch(_ context.Context, req agent.TurnRequest, reserve agent.ReserveSession) (agent.TurnStatus, error) {
	if err := reserve("dest", "turn-cut"); err != nil {
		return agent.TurnStatus{}, err
	}
	if s.reject {
		return agent.TurnStatus{}, agent.ErrUpdating
	}
	panic("lost response")
}

func TestSwitchInterruptedDoesNotResend(t *testing.T) {
	for _, tc := range []struct {
		name   string
		want   store.Delivery
		reject bool
	}{
		{"after commit", store.SwitchUnsent, false},
		{"after dispatch barrier", store.SwitchUncertain, false},
		{"rejected by manager", store.SwitchUnsent, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := openSwitch(t)
			h.deps.Sender = cutSender{h.mgr, tc.reject}
			svc, err := chat.New(h.deps)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "after commit" {
				h.deps.Cache.Notify(func(change store.Change) {
					if change.Switched != "" {
						panic("lost response")
					}
				})
			}
			func() {
				defer func() {
					p := recover()
					if !tc.reject && p != "lost response" || tc.reject && p != nil {
						t.Fatalf("unexpected interruption: %v", p)
					}
				}()
				r, err := svc.SwitchAgent(t.Context(), firstChat, chatswitch.Head{Agent: firstChat.Kind()}, h.target.Kind(), "retry", chat.Turn{Prompt: "continue", Device: "phone"})
				if !tc.reject || !errors.Is(err, agent.ErrUpdating) || r.Delivery != store.SwitchUnsent {
					t.Fatalf("rejection: %+v %v", r, err)
				}
			}()
			h.reopen(t)
			got, err := h.change(t.Context(), h.assigned, "retry", "continue")
			if err != nil || got.Delivery != tc.want || got.TurnID != "turn-cut" || got.Position != 1 || h.target.calls.Load() != 0 {
				t.Fatalf("unexpected replay %+v %v", got, err)
			}
			if page, err := h.deps.Cache.Messages(firstChat, 0, 10); err != nil || len(page.Events) != 2 {
				t.Fatalf("extra rows %+v %v", page, err)
			}
		})
	}
}

func TestSwitchExcludesOnlyItsChat(t *testing.T) {
	h := openSwitch(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	entered, release := make(chan struct{}), make(chan struct{})
	h.deps.Cache.Notify(func(c store.Change) {
		if c.Switched != "" {
			close(entered)
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	})
	h.target.start = func(agent.TurnRequest) error { return errors.New("CLI startup failed") }
	done := make(chan error, 1)
	go func() { _, err := h.change(ctx, firstChat, "one", "continue"); done <- err }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if _, err := h.Send(firstChat, chat.Turn{Prompt: "wrong provider"}); !errors.Is(err, chatswitch.ErrBusy) {
		t.Fatalf("racing send: %v", err)
	}
	if _, _, err := h.Steer(firstChat, chat.Turn{Prompt: "stale steer"}); !errors.Is(err, chatswitch.ErrBusy) {
		t.Fatalf("racing steer: %v", err)
	}
	if err := h.Delete(firstChat); !errors.Is(err, chatswitch.ErrBusy) {
		t.Fatalf("racing delete: %v", err)
	}
	if _, err := h.mgr.Send(agent.TurnRequest{ChatID: string(firstChat), Agent: firstChat.Kind(), Cwd: "/srv/demo", Prompt: "queue"}); !errors.Is(err, errkind.ErrUnavailable) {
		t.Fatalf("direct manager send: %v", err)
	}
	if err := h.mgr.GuardUpdate(true, false); !errors.Is(err, agent.ErrUpdating) {
		t.Fatalf("update: %v", err)
	}
	if err := h.deps.Cache.Sync(session.Meta{Agent: firstChat.Kind(), ID: "other", Cwd: "/srv/demo", UpdatedAt: time.Now()}, []agent.Event{{Kind: agent.EventUserMessage, Text: "other"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Send("codex:other", chat.Turn{Prompt: "normal"}); err != nil {
		t.Fatalf("other chat blocked: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "CLI failure", func() bool { return h.mgr.ActiveChats() == 0 })
	receipt, err := h.change(ctx, h.assigned, "one", "continue")
	if err != nil || receipt.Delivery != store.SwitchAccepted || h.target.calls.Load() != 1 {
		t.Fatalf("failed provider retried: %+v %v", receipt, err)
	}
	if turn, err := h.mgr.Status(receipt.TurnID); err != nil || turn.State != agent.StateFailed || turn.Error != "CLI startup failed" {
		t.Fatalf("startup failure lost: %+v, %v", turn, err)
	}
}

func TestSwitchCancelledOrInvalidKeepsOriginal(t *testing.T) {
	h := openSwitch(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := h.change(ctx, h.assigned, "one", "continue"); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := h.change(t.Context(), firstChat, "", "continue"); !errors.Is(err, errkind.ErrInvalid) {
		t.Fatal(err)
	}
	if _, err := h.change(t.Context(), firstChat, "one", "  "); !errors.Is(err, errkind.ErrInvalid) {
		t.Fatal(err)
	}
	for _, turn := range []chat.Turn{{Prompt: "continue"}, {Prompt: "continue", Device: "phone", From: &chat.Caller{ChatID: "other", App: "outside"}}} {
		if _, err := h.SwitchAgent(t.Context(), firstChat, chatswitch.Head{Agent: firstChat.Kind()}, h.target.Kind(), "one", turn); !errors.Is(err, errkind.ErrDenied) {
			t.Fatal(err)
		}
	}
	if _, err := h.SwitchAgent(t.Context(), firstChat, chatswitch.Head{Agent: firstChat.Kind()}, firstChat.Kind(), "one", chat.Turn{Prompt: "continue", Device: "phone"}); !errors.Is(err, errkind.ErrInvalid) {
		t.Fatal(err)
	}
	if s, err := h.deps.Cache.CurrentSession(firstChat); err != nil || s != firstChat || h.target.calls.Load() != 0 {
		t.Fatalf("unexpected switch %s: %v", s, err)
	}
}

func TestBusySwitchDoesNotQueue(t *testing.T) {
	h := openSwitch(t)
	db := h.deps.Cache
	if err := db.SetStatus(firstChat, "/srv/demo", agent.ChatWorking, time.Now(), store.TurnObservation{}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.change(t.Context(), firstChat, "busy", "continue"); !errors.Is(err, chatswitch.ErrBusy) {
		t.Fatalf("busy switch: %v", err)
	}
	if info, err := db.Info(firstChat); err != nil || info.QueuedCount != 0 || h.target.calls.Load() != 0 {
		t.Fatalf("unexpected queued or started switch: %+v, %v", info, err)
	}
}

func TestDeleteSwitchedChat(t *testing.T) {
	for _, tc := range []struct{ name, changed string }{
		{"unchanged", ""}, {"continued outside", "codex-one"}, {"unsynced head", "claude-chosen"},
		{"same stamp", "claude-chosen"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := openSwitch(t)
			h.target.start = func(req agent.TurnRequest) error {
				return os.WriteFile(filepath.Join(h.dir, "claude-"+req.SessionID), []byte("second\n"), 0600)
			}
			if _, err := h.change(t.Context(), firstChat, "delete", "continue"); err != nil {
				t.Fatal(err)
			}
			h.reopen(t)
			external := "external work\n"
			if tc.changed != "" {
				path := filepath.Join(h.dir, tc.changed)
				before, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if tc.name == "same stamp" {
					external = "edited\n"
				}
				if err := os.WriteFile(path, []byte(external), 0600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
					t.Fatal(err)
				}
			}
			if err := h.Delete(h.assigned); err != nil {
				t.Fatal(err)
			}
			db := h.deps.Cache
			if _, err := db.ChatSessions(h.assigned); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("ranges: %v", err)
			}
			for _, id := range []store.ChatID{firstChat, "claude:chosen"} {
				if db.JoinedSource(id) {
					t.Fatalf("still routed: %s", id)
				}
				if _, err := db.ResolveChatID(id); !errors.Is(err, store.ErrNotFound) {
					t.Fatalf("still assigned: %s: %v", id, err)
				}
			}
			for _, file := range []string{"codex-one", "claude-chosen"} {
				data, err := os.ReadFile(filepath.Join(h.dir, file))
				if file == tc.changed {
					if err != nil || string(data) != external {
						t.Fatalf("lost external work: %s: %v", file, err)
					}
				} else if !os.IsNotExist(err) {
					t.Fatalf("kept unchanged file %s: %v", file, err)
				}
			}
			h.deps.Sync.Once(t.Context())
			if _, err := db.ResolveChatID(h.assigned); !errors.Is(err, store.ErrNotFound) {
				t.Fatalf("revived chat: %v", err)
			}
		})
	}
}

func TestSwitchEmptyHeadAfterFailedStartup(t *testing.T) {
	for _, target := range []agent.Kind{agent.KindClaude, agent.KindCodex, ""} {
		t.Run("send-"+string(target), func(t *testing.T) {
			h := openSwitch(t)
			h.target.start = func(agent.TurnRequest) error { return errors.New("CLI startup failed") }
			failed, err := h.change(t.Context(), firstChat, "fail", "continue")
			if err != nil {
				t.Fatal(err)
			}
			testwait.For(t, "failed startup", func() bool { return h.mgr.ActiveChats() == 0 })
			if st, err := h.mgr.Status(failed.TurnID); err != nil || st.State != agent.StateFailed {
				t.Fatalf("failed turn: %+v %v", st, err)
			}
			h.reopen(t)
			h.target.freshID = "replacement"
			h.target.start = func(req agent.TurnRequest) error {
				if req.Handoff == nil || !strings.Contains(req.Handoff.Text, "first") {
					return errors.New("missing original context on recovery")
				}
				return os.WriteFile(filepath.Join(h.dir, "claude-"+req.SessionID), []byte(req.Prompt+"\n"), 0600)
			}
			req := chat.Turn{Prompt: "continue", Device: "phone"}
			status, _, err := h.SendPicked(t.Context(), h.assigned, req, false, target, nil, "recover")
			if err != nil {
				t.Fatal(err)
			}
			testwait.For(t, "recovery", func() bool { return h.mgr.ActiveChats() == 0 })
			if st, err := h.mgr.Status(status.TurnID); err != nil || st.State != agent.StateDone || st.ChatID != string(firstChat) {
				t.Fatalf("recovered turn: %+v %v", st, err)
			}
			h.reopen(t)
			replay, _, err := h.SendPicked(t.Context(), firstChat, req, false, target, nil, "recover")
			if err != nil || replay.TurnID != status.TurnID {
				t.Fatalf("replay %+v, %v", replay, err)
			}
			want, count := store.ChatID("claude:replacement"), 2
			if target == firstChat.Kind() {
				want, count = firstChat, 3
			}
			ranges, err := h.deps.Cache.ChatSessions(h.assigned)
			if err != nil || len(ranges) != count || ranges[count-1].Session != want || h.deps.Cache.HookAlias(want) != firstChat {
				t.Fatalf("ranges: %+v, %v", ranges, err)
			}
			page, err := h.deps.Cache.Messages(firstChat, 0, 20)
			if err != nil || len(page.Events) != count+1 || page.Events[0].Text != "first" || page.Events[count].Text != "continue" {
				t.Fatalf("history: %+v, %v", page, err)
			}
		})
	}
}

// forkingAgent copies one of its files under a new id, as an agent's own fork
// does. With shares, the copy still reads the original's file, as Codex's do.
type forkingAgent struct {
	*fileAgent
	shares bool
}

func (a forkingAgent) Fork(_ context.Context, req agent.ForkRequest) (string, error) {
	data, err := os.ReadFile(filepath.Join(a.dir, string(a.kind)+"-"+req.SessionID))
	if err != nil {
		return "", err
	}
	return "copy", os.WriteFile(filepath.Join(a.dir, string(a.kind)+"-copy"), data, 0600)
}

func (a forkingAgent) CheckDelete(m session.Meta) error {
	if _, err := os.Stat(filepath.Join(a.dir, string(a.kind)+"-copy")); a.shares && err == nil && m.ID != "copy" {
		return errkind.ErrInvalid.Errorf("delete the fork first")
	}
	return nil
}

func (a forkingAgent) Delete(m session.Meta) error {
	if err := a.CheckDelete(m); err != nil {
		return err
	}
	return session.RemoveFiles(m)
}

func openFork(t *testing.T, shares bool) *switchHarness {
	t.Helper()
	h := openSwitch(t)
	h.source = func(a *fileAgent) fileProvider { return forkingAgent{a, shares} }
	h.target.start = func(req agent.TurnRequest) error {
		return os.WriteFile(filepath.Join(h.dir, "claude-"+req.SessionID), []byte(req.Prompt+"\n"), 0600)
	}
	h.reopen(t)
	return h
}

func (h *switchHarness) files(t *testing.T) string {
	t.Helper()
	var names []string
	for _, kind := range []string{"claude", "codex"} {
		found, err := filepath.Glob(filepath.Join(h.dir, kind+"-*"))
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range found {
			names = append(names, filepath.Base(path))
		}
	}
	return strings.Join(names, " ")
}

// A switched chat whose first session a fork still reads is refused before any
// of its files go, and can be deleted once the fork is.
func TestDeleteSwitchedChatWithAFork(t *testing.T) {
	h := openFork(t, true)
	f, err := h.Fork(t.Context(), firstChat, "phone", chat.Turn{}, chat.ForkTo{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.change(t.Context(), firstChat, "switch", "continue"); err != nil {
		t.Fatal(err)
	}
	h.reopen(t)
	const all = "claude-chosen codex-copy codex-one"
	if err := h.Delete(firstChat); !errors.Is(err, errkind.ErrInvalid) || h.files(t) != all {
		t.Fatalf("delete: %v, left %q", err, h.files(t))
	}
	page, err := h.deps.Cache.Messages(firstChat, 0, 20)
	if err != nil || len(page.Events) != 3 {
		t.Fatalf("refused chat reads %+v, %v", page.Events, err)
	}
	for _, id := range []store.ChatID{f.ChatID, firstChat} {
		if err := h.Delete(id); err != nil {
			t.Fatalf("delete %s: %v", id, err)
		}
	}
	h.deps.Sync.Once(t.Context())
	list, err := h.deps.Cache.Chats(store.ChatQuery{})
	if err != nil || len(list.Chats) != 0 || h.files(t) != "" {
		t.Fatalf("left %+v %q, %v", list.Chats, h.files(t), err)
	}
}

// A copy that was switched and its original are deleted apart.
func TestDeleteAForkOrItsOriginal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		original bool
		files    string
	}{
		{name: "copy", files: "codex-one"},
		{name: "original", original: true, files: "claude-chosen"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := openFork(t, false)
			f, err := h.Fork(t.Context(), firstChat, "phone", chat.Turn{Prompt: "continue", Device: "phone"}, chat.ForkTo{Agent: h.target.Kind()})
			if err != nil || f.SendErr != nil {
				t.Fatal(err, f.SendErr)
			}
			h.reopen(t)
			gone, keeps := f.ChatID, firstChat
			if tc.original {
				gone, keeps = keeps, gone
			}
			if err := h.Delete(gone); err != nil {
				t.Fatal(err)
			}
			h.deps.Sync.Once(t.Context())
			list, err := h.deps.Cache.Chats(store.ChatQuery{})
			if err != nil || len(list.Chats) != 1 || list.Chats[0].ID != keeps || h.files(t) != tc.files {
				t.Fatalf("left %+v %q, %v", list.Chats, h.files(t), err)
			}
			page, err := h.deps.Cache.Messages(keeps, 0, 20)
			if err != nil || len(page.Events) == 0 || page.Events[0].Text != "first" {
				t.Fatalf("kept chat reads %+v, %v", page.Events, err)
			}
		})
	}
}

// A chat that came back to its first agent uses that file twice, and one whose
// new agent never started has a session with no file.
func TestDeleteAfterReturningOrAFailedStart(t *testing.T) {
	for _, name := range []string{"returned", "failed start"} {
		t.Run(name, func(t *testing.T) {
			h := openFork(t, false)
			if name == "failed start" {
				h.target.start = func(agent.TurnRequest) error { return errors.New("CLI startup failed") }
			}
			if _, err := h.change(t.Context(), firstChat, "switch", "continue"); err != nil {
				t.Fatal(err)
			}
			h.reopen(t)
			if name == "returned" {
				if _, _, err := h.SendPicked(t.Context(), firstChat, chat.Turn{Prompt: "back", Device: "phone"}, false, firstChat.Kind(), nil, "back"); err != nil {
					t.Fatal(err)
				}
				h.reopen(t)
				if ranges, err := h.deps.Cache.ChatSessions(h.assigned); err != nil || len(ranges) != 3 || ranges[2].Session != firstChat {
					t.Fatalf("ranges %+v, %v", ranges, err)
				}
			}
			if err := h.Delete(firstChat); err != nil {
				t.Fatal(err)
			}
			h.deps.Sync.Once(t.Context())
			list, err := h.deps.Cache.Chats(store.ChatQuery{})
			if err != nil || len(list.Chats) != 0 || h.files(t) != "" {
				t.Fatalf("left %+v %q, %v", list.Chats, h.files(t), err)
			}
		})
	}
}

// A fork with another agent picked starts on it with its first message and
// leaves the original on its own agent.
func TestForkToAnotherAgentSwitchesOnlyTheCopy(t *testing.T) {
	h := openFork(t, false)
	db := h.deps.Cache
	h.target.start = func(req agent.TurnRequest) error {
		if err := os.WriteFile(filepath.Join(h.dir, "claude-"+req.SessionID), []byte(req.Prompt+"\n"), 0600); err != nil {
			return err
		}
		h.deps.Sync.Once(t.Context())
		return nil
	}

	f, err := h.Fork(t.Context(), firstChat, "phone", chat.Turn{Prompt: "continue", Device: "phone"}, chat.ForkTo{Agent: h.target.Kind()})
	if err != nil || f.SendErr != nil || f.ChatID == firstChat || f.Turn.TurnID == "" {
		t.Fatalf("fork: %+v, %v", f, err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if st, _, err := h.mgr.Wait(ctx, f.Turn.TurnID); err != nil || st.State != agent.StateDone || st.ChatID != string(f.ChatID) || st.Agent != h.target.Kind() {
		t.Fatalf("turn %+v %v", st, err)
	}
	if head, err := db.CurrentSession(f.ChatID); err != nil || head != "claude:chosen" {
		t.Fatalf("the copy is on %q, %v", head, err)
	}
	if head, err := db.CurrentSession(firstChat); err != nil || head != firstChat {
		t.Fatalf("the original moved to %q, %v", head, err)
	}
	original, err := db.Messages(firstChat, 0, 20)
	if err != nil || len(original.Events) != 1 || original.Events[0].Text != "first" {
		t.Fatalf("original: %+v %v", original.Events, err)
	}
	page, err := db.Messages(f.ChatID, 0, 20)
	if err != nil || len(page.Events) < 3 || page.Events[0].Text != "first" || page.Events[len(page.Events)-1].Text != "continue" ||
		!strings.Contains(page.Events[len(page.Events)-2].Text, "switch_agent") {
		t.Fatalf("copy: %+v %v", page.Events, err)
	}
	list, err := db.Chats(store.ChatQuery{})
	if err != nil || len(list.Chats) != 2 {
		t.Fatalf("drawer: %+v %v", list, err)
	}
}

// voiceAgent joins lines spoken back to back into one message, as Codex does
// with a voice session's segments, and says when it still runs agents.
type voiceAgent struct {
	*fileAgent
	delegating *atomic.Bool
}

func (a voiceAgent) Delegating(chatID string) bool {
	return chatID == string(firstChat) && a.delegating.Load()
}

func (voiceAgent) Normalize(events []agent.Event) []agent.Event {
	var out []agent.Event
	for _, e := range events {
		if n := len(out) - 1; n >= 0 && strings.HasPrefix(out[n].Text, "voice ") && strings.HasPrefix(e.Text, "voice ") {
			out[n].Text += " " + strings.TrimPrefix(e.Text, "voice ")
			continue
		}
		out = append(out, e)
	}
	return out
}

func openVoice(t *testing.T) (*switchHarness, *atomic.Bool, *fileAgent) {
	t.Helper()
	h := openSwitch(t)
	h.target.start = func(req agent.TurnRequest) error {
		return os.WriteFile(filepath.Join(h.dir, "claude-chosen"), []byte(req.Prompt+"\n"), 0600)
	}
	if err := os.WriteFile(filepath.Join(h.dir, "codex-one"), []byte("voice review this\n"), 0600); err != nil {
		t.Fatal(err)
	}
	busy := new(atomic.Bool)
	var first *fileAgent
	h.source = func(a *fileAgent) fileProvider { first = a; return voiceAgent{a, busy} }
	h.reopen(t)
	return h, busy, first
}

// Words spoken into a session after the chat left it can join its last
// message there. Neither the chat nor the next agent's note may carry them.
func TestHandoffLeavesOutWordsAfterTheCut(t *testing.T) {
	h, _, first := openVoice(t)
	if _, err := h.change(t.Context(), firstChat, "away", "continue"); err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "settled turn", func() bool { return h.mgr.ActiveChats() == 0 })
	if err := os.WriteFile(filepath.Join(h.dir, "codex-one"), []byte("voice review this\nvoice private details\n"), 0600); err != nil {
		t.Fatal(err)
	}
	h.deps.Sync.Once(t.Context())

	var note string
	first.start = func(req agent.TurnRequest) error {
		note = req.Handoff.Text
		return os.WriteFile(filepath.Join(h.dir, "codex-chosen"), []byte(req.Prompt+"\n"), 0600)
	}
	_, err := h.SwitchAgent(t.Context(), firstChat, chatswitch.Head{Agent: h.target.Kind(), Position: 1}, firstChat.Kind(), "back", chat.Turn{Prompt: "continue", Device: "phone"})
	if err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "settled turn", func() bool { return h.mgr.ActiveChats() == 0 })
	if !strings.Contains(note, "review this") || strings.Contains(note, "private") {
		t.Errorf("handoff note: %q", note)
	}
	page, err := h.deps.Cache.Messages(firstChat, 0, 50)
	if err != nil || len(page.Events) == 0 || page.Events[0].Text != "voice review this" {
		t.Errorf("chat: %+v %v", page.Events, err)
	}
}

// openingSender runs opened once the new agent has its session, before the
// switch is saved.
type openingSender struct {
	*agent.Manager
	opened func()
}

func (s openingSender) SendSwitch(ctx context.Context, req agent.TurnRequest, reserve agent.ReserveSession) (agent.TurnStatus, error) {
	return s.Manager.SendSwitch(ctx, req, func(sessionID, turnID string) error {
		s.opened()
		return reserve(sessionID, turnID)
	})
}

// Work the agent handed out can outlast its turn: the chat waits for it, and
// only for as long as the live process says so.
func TestSwitchWaitsForDelegatedWork(t *testing.T) {
	h, busy, _ := openVoice(t)
	busy.Store(true)
	if _, err := h.change(t.Context(), firstChat, "early", "continue"); !errors.Is(err, chatswitch.ErrBusy) {
		t.Fatalf("switch with agents running: %v", err)
	}
	busy.Store(false)
	// The old agent goes back to work while the new one opens.
	h.deps.Sender = openingSender{h.mgr, func() { busy.Store(true) }}
	svc, err := chat.New(h.deps)
	if err != nil {
		t.Fatal(err)
	}
	at := chatswitch.Head{Agent: firstChat.Kind()}
	if _, err := svc.SwitchAgent(t.Context(), firstChat, at, h.target.Kind(), "during", chat.Turn{Prompt: "continue", Device: "phone"}); !errors.Is(err, chatswitch.ErrBusy) {
		t.Fatalf("switch with agents started meanwhile: %v", err)
	}
	busy.Store(false)
	if _, err := h.change(t.Context(), firstChat, "later", "continue"); err != nil {
		t.Fatal(err)
	}
}
