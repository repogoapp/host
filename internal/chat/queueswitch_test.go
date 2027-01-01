package chat_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chat"
	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/testwait"
)

// turnAgent keeps a file per session and holds a turn whose prompt is "hold"
// until released.
type turnAgent struct {
	*fileAgent
	mu      sync.Mutex
	ran     []agent.TurnRequest
	refuse  error
	opening chan struct{} // holds a session from opening until closed
	hold    chan struct{}
	helpers bool
	// touches has it write to a session's file as it reopens it.
	touches bool
}

func (a *turnAgent) Delegating(string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.helpers
}

func (a *turnAgent) set(change func()) {
	a.mu.Lock()
	defer a.mu.Unlock()
	change()
}

func (a *turnAgent) prompts() (out []string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, r := range a.ran {
		out = append(out, r.Prompt)
	}
	return out
}

func (a *turnAgent) Send(ctx context.Context, req agent.TurnRequest, io agent.TurnIO) (agent.Result, error) {
	a.mu.Lock()
	refuse, opening, touches := a.refuse, a.opening, a.touches
	a.mu.Unlock()
	if opening != nil {
		a.calls.Add(1)
		<-opening
	}
	if refuse != nil {
		return agent.Result{}, refuse
	}
	session := req.SessionID
	if session == "" {
		session = "fresh"
	} else if touches {
		if err := a.write(session, "settings"); err != nil {
			return agent.Result{}, err
		}
	}
	if err := io.Session(session, ""); err != nil {
		return agent.Result{}, err
	}
	a.set(func() { a.ran = append(a.ran, req) })
	if err := a.write(session, req.Prompt); err != nil {
		return agent.Result{}, err
	}
	if req.Prompt == "hold" {
		select {
		case <-a.hold:
		case <-ctx.Done():
			return agent.Result{}, ctx.Err()
		}
	}
	return agent.Result{SessionID: session}, nil
}

func (a *turnAgent) write(session, line string) error {
	f, err := os.OpenFile(filepath.Join(a.dir, string(a.kind)+"-"+session), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(line + "\n")
	return err
}

type queueHarness struct {
	*switchHarness
	codex, claude *turnAgent
}

// openQueue is a chat with codex running a turn that ends when released.
func openQueue(t *testing.T) *queueHarness {
	t.Helper()
	h := &queueHarness{switchHarness: openSwitch(t)}
	h.source = func(a *fileAgent) fileProvider {
		h.codex = &turnAgent{fileAgent: a, hold: make(chan struct{})}
		return h.codex
	}
	h.claude = &turnAgent{fileAgent: h.target, hold: make(chan struct{})}
	h.to = h.claude
	h.reopen(t)
	h.send(t, "hold", agent.KindCodex, "")
	testwait.For(t, "the running turn", func() bool { return len(h.codex.prompts()) == 1 })
	return h
}

func (h *queueHarness) send(t *testing.T, prompt string, to agent.Kind, model string) agent.TurnStatus {
	t.Helper()
	st, _, err := h.SendPicked(t.Context(), firstChat, chat.Turn{Prompt: prompt, Device: "phone", Config: agent.TurnConfig{Model: model}}, false, to, nil, prompt)
	if err != nil {
		t.Fatalf("send %q to %s: %v", prompt, to, err)
	}
	return st
}

func (h *queueHarness) queued(t *testing.T) []store.QueuedTurn {
	t.Helper()
	q, err := h.Queue(firstChat)
	if err != nil {
		t.Fatal(err)
	}
	return q.Queued
}

func (h *queueHarness) settled() bool { return h.mgr.ActiveChats() == 0 }

func (h *queueHarness) current(t *testing.T) agent.Kind {
	t.Helper()
	id, err := h.deps.Cache.CurrentSession(firstChat)
	if err != nil {
		t.Fatal(err)
	}
	return id.Kind()
}

// Each queued message runs in order on the agent and model picked for it.
func TestQueuedMessagesRunOnTheAgentPicked(t *testing.T) {
	h := openQueue(t)
	for _, m := range []struct {
		prompt string
		to     agent.Kind
		model  string
	}{{"one", agent.KindClaude, "opus"}, {"two", agent.KindClaude, "haiku"}, {"three", agent.KindCodex, "gpt"}, {"four", agent.KindClaude, ""}} {
		if st := h.send(t, m.prompt, m.to, m.model); st.State != agent.StateQueued || st.Agent != m.to {
			t.Fatalf("%s: %+v", m.prompt, st)
		}
	}
	if q := h.queued(t); len(q) != 4 || q[0].Agent != "claude" || q[0].Model != "opus" || q[2].Agent != "codex" {
		t.Fatalf("queue: %+v", q)
	}
	if got := h.current(t); got != agent.KindCodex {
		t.Fatalf("queueing switched the chat to %s", got)
	}
	close(h.codex.hold)
	testwait.For(t, "every queued turn", func() bool {
		return len(h.codex.prompts()) == 2 && len(h.claude.prompts()) == 3 && h.settled()
	})
	if got := h.claude.prompts(); !slices.Equal(got, []string{"one", "two", "four"}) {
		t.Errorf("claude ran %v", got)
	}
	first, second, back := h.claude.ran[0], h.claude.ran[1], h.codex.ran[1]
	if first.Config.Model != "opus" || first.Handoff == nil || first.Device != "phone" {
		t.Errorf("first on claude: %+v", first)
	}
	if second.Config.Model != "haiku" || second.SessionID != "fresh" || second.Handoff != nil {
		t.Errorf("second continues claude: %+v", second)
	}
	if back.Config.Model != "gpt" || back.SessionID != firstChat.SessionID() || back.Handoff == nil {
		t.Errorf("back on codex: %+v", back)
	}
	if h.current(t) != agent.KindClaude || len(h.queued(t)) != 0 {
		t.Errorf("ended on %s with %+v queued", h.current(t), h.queued(t))
	}
}

// A switch that fails keeps the message and what follows it, with the reason,
// and Send Now tries again.
func TestQueuedSwitchThatFailsKeepsTheMessage(t *testing.T) {
	h := openQueue(t)
	h.claude.set(func() { h.claude.refuse = errors.New("sign in to Claude first") })
	one := h.send(t, "one", agent.KindClaude, "opus")
	h.send(t, "two", agent.KindCodex, "")
	close(h.codex.hold)
	testwait.For(t, "the reason", func() bool { q := h.queued(t); return len(q) == 2 && q[0].Problem != "" })
	if q := h.queued(t); !strings.Contains(q[0].Problem, "sign in") || q[1].Problem != "" || h.current(t) != agent.KindCodex {
		t.Fatalf("on %s: %+v", h.current(t), q)
	}
	if _, err := h.mgr.SendQueued(one.TurnID, "phone"); err == nil || !strings.Contains(err.Error(), "sign in") {
		t.Fatalf("Send Now while it still fails: %v", err)
	}
	h.claude.set(func() { h.claude.refuse = nil })
	h.reopenQueue(t)
	if q := h.queued(t); len(q) != 2 || !strings.Contains(q[0].Problem, "sign in") {
		t.Fatalf("after a restart: %+v", q)
	}
	if st, err := h.mgr.SendQueued(one.TurnID, device.ID("tablet")); err != nil || st.TurnID != one.TurnID || st.Agent != agent.KindClaude {
		t.Fatalf("Send Now: %+v %v", st, err)
	}
	testwait.For(t, "the message", func() bool { return len(h.claude.prompts()) == 1 && h.settled() })
	if ran := h.claude.ran[0]; ran.Config.Model != "opus" || ran.Device != "tablet" || h.current(t) != agent.KindClaude {
		t.Fatalf("ran %+v on %s", ran, h.current(t))
	}
	if q := h.queued(t); len(q) != 1 || q[0].Prompt != "two" {
		t.Fatalf("left %+v", q)
	}
}

func (h *queueHarness) reopenQueue(t *testing.T) {
	t.Helper()
	h.reopen(t)
	queues, err := h.deps.Cache.LoadQueues()
	if err != nil {
		t.Fatal(err)
	}
	h.mgr.Restore(queues)
}

// A queued switch waits for helpers the old agent still has out, without
// failing, and can be edited or removed meanwhile.
func TestQueuedSwitchWaitsForHelpers(t *testing.T) {
	h := openQueue(t)
	h.codex.set(func() { h.codex.helpers = true })
	gone := h.send(t, "gone", agent.KindClaude, "")
	kept := h.send(t, "kept", agent.KindClaude, "")
	close(h.codex.hold)
	testwait.For(t, "the running turn to end", h.settled)
	if err := h.mgr.RemoveQueued(gone.TurnID); err != nil {
		t.Fatal(err)
	}
	if err := h.mgr.EditQueued(kept.TurnID, "edited"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.mgr.SendQueued(kept.TurnID, "phone"); err == nil {
		t.Fatal("Send Now ran beside the helpers")
	}
	if q := h.queued(t); len(q) != 1 || q[0].Prompt != "edited" || h.current(t) != agent.KindCodex {
		t.Fatalf("waiting: %+v", q)
	}
	h.codex.set(func() { h.codex.helpers = false })
	if _, err := h.mgr.SendQueued(kept.TurnID, "phone"); err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "the message", func() bool { return slices.Equal(h.claude.prompts(), []string{"edited"}) && h.settled() })
}

// The helpers finishing is enough: nothing has to be pressed.
func TestQueuedSwitchStartsOnceHelpersFinish(t *testing.T) {
	h := openQueue(t)
	h.codex.set(func() { h.codex.helpers = true })
	h.send(t, "later", agent.KindClaude, "")
	close(h.codex.hold)
	testwait.For(t, "the running turn to end", h.settled)
	h.codex.set(func() { h.codex.helpers = false })
	testwait.For(t, "the message", func() bool { return len(h.claude.prompts()) == 1 && h.settled() })
}

// An agent handing a chat over is told it is busy instead of queueing.
func TestAgentsSwitchDoesNotQueue(t *testing.T) {
	h := openQueue(t)
	by := &chat.Caller{ChatID: "claude:other", Config: agent.TurnConfig{PermissionMode: agent.PermissionFullAccess}}
	if _, _, err := h.SendPicked(t.Context(), firstChat, chat.Turn{Prompt: "mine", From: by}, false, agent.KindClaude, nil, "agent"); !errors.Is(err, chatswitch.ErrBusy) {
		t.Fatalf("got %v", err)
	}
	if q := h.queued(t); len(q) != 0 {
		t.Fatalf("queued %+v", q)
	}
	close(h.codex.hold)
	testwait.For(t, "settled turn", h.settled)
}

// A message sent while the next agent is still starting waits behind it.
func TestMessagesQueueWhileTheNextAgentStarts(t *testing.T) {
	h := openQueue(t)
	opening := make(chan struct{})
	h.claude.set(func() { h.claude.opening = opening })
	h.send(t, "one", agent.KindClaude, "")
	close(h.codex.hold)
	testwait.For(t, "the running turn to end", h.settled)
	h.send(t, "two", agent.KindClaude, "")
	h.send(t, "three", agent.KindCodex, "")
	if q := h.queued(t); len(q) != 3 {
		t.Fatalf("queued %+v", q)
	}
	close(opening)
	testwait.For(t, "every message", func() bool {
		return slices.Equal(h.claude.prompts(), []string{"one", "two"}) && len(h.codex.prompts()) == 2 && h.settled()
	})
}

func TestQueuedSwitchWithOnlyAnAttachment(t *testing.T) {
	t.Setenv("REPOGO_HOME", t.TempDir())
	h := openQueue(t)
	turn := chat.Turn{Device: "phone", Attachments: []agent.Upload{{Name: "note.txt", Data: []byte("hello")}}}
	st, _, err := h.SendPicked(t.Context(), firstChat, turn, false, agent.KindClaude, nil, "file")
	if err != nil || st.State != agent.StateQueued {
		t.Fatalf("queue: %+v %v", st, err)
	}
	files := h.queued(t)[0].Attachments
	close(h.codex.hold)
	testwait.For(t, "delivery or refusal", func() bool {
		q := h.queued(t)
		return len(q) > 0 && q[0].Problem != "" || len(h.claude.prompts()) == 1 && h.settled()
	})
	if q := h.queued(t); len(q) != 0 {
		t.Fatalf("still queued: %+v", q)
	}
	if len(files) != 1 || !slices.Equal(h.claude.ran[0].Attachments, files) {
		t.Fatalf("delivered %+v, want %+v", h.claude.ran[0].Attachments, files)
	}
}

func TestDirectSwitchRunsBeforeMessagesQueuedDuringStartup(t *testing.T) {
	h := openQueue(t)
	close(h.codex.hold)
	testwait.For(t, "idle chat", h.settled)
	h.deps.Sync.Once(t.Context())
	opening := make(chan struct{})
	h.claude.set(func() { h.claude.opening = opening })
	first := make(chan error, 1)
	go func() {
		_, _, err := h.SendPicked(t.Context(), firstChat, chat.Turn{Prompt: "one", Device: "tablet"}, false, agent.KindClaude, nil, "one")
		first <- err
	}()
	testwait.For(t, "the new session opening", func() bool { return h.claude.calls.Load() == 1 })
	h.send(t, "two", agent.KindClaude, "")
	close(opening)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "both turns", func() bool { return len(h.claude.prompts()) == 2 && h.settled() })
	if got := h.claude.prompts(); !slices.Equal(got, []string{"one", "two"}) {
		t.Fatalf("delivery order: %v", got)
	}
}

// A history that never settles holds the message with words a user can act on.
func TestQueuedSwitchSaysTheHistoryCouldNotBeRead(t *testing.T) {
	h := openQueue(t)
	h.claude.set(func() { h.claude.refuse = store.ErrBoundary })
	h.send(t, "one", agent.KindClaude, "")
	close(h.codex.hold)
	testwait.For(t, "the reason", func() bool { q := h.queued(t); return len(q) == 1 && q[0].Problem != "" })
	if got := h.queued(t)[0].Problem; !strings.Contains(got, "couldn't read the whole chat") || strings.Contains(got, "boundary") {
		t.Errorf("problem %q", got)
	}
}

// An agent that writes to its old session while reopening it makes that one
// unsafe to resume. The message still goes through, to a fresh session, once.
func TestDirectSwitchSurvivesASessionThatChangesAsItOpens(t *testing.T) {
	h := openQueue(t)
	close(h.codex.hold)
	testwait.For(t, "the first turn", h.settled)
	h.deps.Sync.Once(t.Context())
	h.send(t, "one", agent.KindClaude, "")
	testwait.For(t, "the switch away", func() bool { return len(h.claude.prompts()) == 1 && h.settled() })
	h.deps.Sync.Once(t.Context())
	h.codex.set(func() { h.codex.touches = true })
	h.send(t, "two", agent.KindCodex, "")
	testwait.For(t, "the switch back", func() bool { return len(h.codex.prompts()) == 2 && h.settled() })
	if got := h.codex.prompts(); !slices.Equal(got, []string{"hold", "two"}) {
		t.Fatalf("delivered %v", got)
	}
	id, err := h.deps.Cache.CurrentSession(firstChat)
	if err != nil || id != "codex:fresh" {
		t.Fatalf("running on %q: %v", id, err)
	}
}

// The host may not have read the last turn's file yet when the next message
// goes to another agent.
func TestDirectSwitchRightAfterATurn(t *testing.T) {
	h := openQueue(t)
	close(h.codex.hold)
	testwait.For(t, "the first turn", h.settled)
	h.send(t, "one", agent.KindClaude, "")
	testwait.For(t, "the switch", func() bool { return len(h.claude.prompts()) == 1 && h.settled() })
}

// One retry only: a history that stays unreadable is an error.
func TestDirectSwitchGivesUpOnAnUnreadableHistory(t *testing.T) {
	h := openQueue(t)
	close(h.codex.hold)
	testwait.For(t, "the first turn", h.settled)
	h.claude.set(func() { h.claude.refuse = store.ErrBoundary })
	_, _, err := h.SendPicked(t.Context(), firstChat, chat.Turn{Prompt: "one", Device: "phone"}, false, agent.KindClaude, nil, "one")
	if !errors.Is(err, store.ErrBoundary) {
		t.Fatalf("send: %v", err)
	}
	if got := h.current(t); got != agent.KindCodex {
		t.Fatalf("chat moved to %s", got)
	}
}
