package agent

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/testwait"
)

// steeringAdapter runs each turn until it is ended or cancelled, and takes
// steered input unless it refuses. A test reports what was read itself, or
// has it read at once, as an agent that is told right away does.
type steeringAdapter struct {
	kind    Kind
	turns   chan runningTurn
	steered chan string // "<turn id>:<prompt>"
	refuse  bool
	atOnce  bool
	back    bool // what it says when asked for a message back
	io      *TurnIO
}

type runningTurn struct {
	prompt string
	end    chan struct{}
}

func newSteeringAdapter() *steeringAdapter {
	return &steeringAdapter{kind: KindClaude, turns: make(chan runningTurn, 8), steered: make(chan string, 8)}
}

func (a *steeringAdapter) Kind() Kind       { return a.kind }
func (a *steeringAdapter) Available() error { return nil }
func (a *steeringAdapter) Send(ctx context.Context, req TurnRequest, io TurnIO) (Result, error) {
	a.io = &io
	end := make(chan struct{})
	a.turns <- runningTurn{req.Prompt, end}
	select {
	case <-ctx.Done():
		return Result{}, ctx.Err()
	case <-end:
		return Result{}, nil
	}
}

func (a *steeringAdapter) Steer(_ context.Context, turnID, id string, req TurnRequest) error {
	if a.refuse {
		return errors.New("no active turn to steer")
	}
	a.steered <- turnID + ":" + req.Prompt
	if a.atOnce {
		a.io.ReportRead(id)
	}
	return nil
}

func (a *steeringAdapter) Unsteer(context.Context, string, string) bool { return a.back }

func (a *steeringAdapter) next(t *testing.T) runningTurn {
	t.Helper()
	select {
	case turn := <-a.turns:
		return turn
	case <-time.After(3 * time.Second):
		t.Fatal("no turn ran")
		return runningTurn{}
	}
}

// steerHarness is a chat running "first", with what its queue saved.
type steerHarness struct {
	*Manager
	adapter *steeringAdapter
	saved   *savedQueues
	req     TurnRequest
	first   TurnStatus
	running runningTurn
}

func steering(t *testing.T, change func(*steeringAdapter)) *steerHarness {
	t.Helper()
	h := &steerHarness{adapter: newSteeringAdapter(), saved: &savedQueues{},
		req: TurnRequest{ChatID: "claude:s1", SessionID: "s1", Cwd: t.TempDir(), Agent: KindClaude, Prompt: "first"}}
	if change != nil {
		change(h.adapter)
	}
	other := newSteeringAdapter()
	other.kind = KindCodex
	h.Manager = NewManager(discard(), h.saved.hooks(), h.adapter, other)
	// A steer into an idle chat is a turn of its own.
	var steered bool
	var err error
	if h.first, steered, err = h.Steer(h.req); err != nil || steered || h.first.State != StateRunning {
		t.Fatalf("steer into an idle chat: %#v steered=%v: %v", h.first, steered, err)
	}
	h.running = h.adapter.next(t)
	t.Cleanup(func() { _ = h.StopAll(context.Background()) })
	return h
}

// queue adds a turn behind the running one.
func (h *steerHarness) queue(t *testing.T, prompt string, change func(*TurnRequest)) TurnStatus {
	t.Helper()
	req := h.req
	req.Prompt = prompt
	if change != nil {
		change(&req)
	}
	status, err := h.Send(req)
	if err != nil || status.State != StateQueued {
		t.Fatalf("queue %q: %#v: %v", prompt, status, err)
	}
	return status
}

func (h *steerHarness) steer(t *testing.T, prompt string) (TurnStatus, bool) {
	t.Helper()
	req := h.req
	req.Prompt = prompt
	status, steered, err := h.Steer(req)
	if err != nil {
		t.Fatal(err)
	}
	return status, steered
}

// ends ends the running turn and waits for the chat to move on.
func (h *steerHarness) ends(t *testing.T) {
	t.Helper()
	close(h.running.end)
	testwait.For(t, "the turn to end", func() bool { s, _ := h.Status(h.first.TurnID); return s.State == StateDone })
}

// A message the agent has at once is in the running turn, and never shows as
// queued on the way.
func TestSteerReadAtOnceJoinsTheRunningTurn(t *testing.T) {
	h := steering(t, func(a *steeringAdapter) { a.atOnce = true })
	status, steered := h.steer(t, "answer")
	if !steered || status.TurnID != h.first.TurnID {
		t.Fatalf("steer %#v steered=%v, want the running turn", status, steered)
	}
	if got := <-h.adapter.steered; got != h.first.TurnID+":answer" {
		t.Fatalf("adapter steered %q", got)
	}
	for _, save := range h.saved.saves {
		if len(save.queued) != 0 {
			t.Fatalf("saved %+v: it would flash in the queue", save)
		}
	}
}

// Until the agent has read a message it is still in the queue, so it is
// always on screen; reading it takes it off without a turn of its own.
func TestSteerWaitsInTheQueueUntilItIsRead(t *testing.T) {
	h := steering(t, nil)
	status, steered := h.steer(t, "answer")
	if steered || status.State != StateQueued {
		t.Fatalf("unread steer %#v steered=%v, want it queued", status, steered)
	}
	if got := h.saved.last().queued; len(got) != 1 || !got[0].Steering || got[0].TurnID != status.TurnID {
		t.Fatalf("saved %+v, want one steering turn", got)
	}
	h.adapter.io.ReportRead(status.TurnID)
	if got := h.saved.last().queued; len(got) != 0 {
		t.Fatalf("saved %+v once read, want nothing", got)
	}
	if s, _ := h.Status(status.TurnID); s.State != StateDone {
		t.Fatalf("read message is %s, want done", s.State)
	}
	if s, _ := h.Status(h.first.TurnID); s.State != StateRunning {
		t.Fatalf("the turn it went into is %s", s.State)
	}
	h.ends(t)
	testwait.For(t, "an idle chat", func() bool { return h.ActiveChats() == 0 })
	if len(h.adapter.turns) != 0 {
		t.Fatal("a message the agent read ran again")
	}
}

func TestSteerQueuesWhenTheAgentRefuses(t *testing.T) {
	h := steering(t, func(a *steeringAdapter) { a.refuse = true })
	status, steered := h.steer(t, "answer")
	if steered || status.State != StateQueued || status.TurnID == h.first.TurnID {
		t.Fatalf("refused steer %#v steered=%v, want a queued turn", status, steered)
	}
	if got := h.saved.last().queued; len(got) != 1 || got[0].Steering {
		t.Fatalf("saved %+v, want one waiting turn", got)
	}
}

func TestSteerQueuesForAnAgentThatCannot(t *testing.T) {
	m := NewManager(discard(), quiet(), blockingAdapter{})
	req := TurnRequest{ChatID: "claude:s1", Cwd: t.TempDir(), Agent: KindClaude, Prompt: "first"}
	first, err := m.Send(req)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop(first.TurnID)
	second, steered, err := m.Steer(req)
	if err != nil || steered || second.State != StateQueued {
		t.Fatalf("got %#v steered=%v: %v", second, steered, err)
	}
	m.Stop(second.TurnID)
}

// Send Now mid-turn answers the running turn, once however often it's tapped.
// When the turn ends first the message runs next, before what was ahead of it.
func TestSendNowMidTurnRunsNextWhenTheTurnEndsFirst(t *testing.T) {
	h := steering(t, nil)
	h.queue(t, "a", nil)
	b := h.queue(t, "b", nil)
	for range 2 {
		if status, err := h.SendQueued(b.TurnID, "phone"); err != nil || status.TurnID != h.first.TurnID {
			t.Fatalf("send now %#v: %v, want the running turn", status, err)
		}
	}
	if len(h.adapter.steered) != 1 {
		t.Fatalf("sent %d times", len(h.adapter.steered))
	}
	if got := h.saved.last().queued; !slices.Equal(prompts(got), []string{"a", "b"}) || !got[1].Steering {
		t.Fatalf("saved %+v, want b steering in its place", got)
	}
	h.ends(t)
	if got := h.adapter.next(t); got.prompt != "b" {
		t.Fatalf("%q ran next, want b", got.prompt)
	}
	if got := h.saved.last().queued; len(got) != 1 || got[0].Steering {
		t.Fatalf("saved %+v, want a waiting", got)
	}
}

// A message that can't join the running turn keeps its place, with the answer
// apps already know, and isn't offered to an agent that would run it wrong.
func TestSendNowMidTurnRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		adapter func(*steeringAdapter)
		req     func(*TurnRequest)
	}{
		"the agent refuses": {adapter: func(a *steeringAdapter) { a.refuse = true }},
		"another agent":     {req: func(r *TurnRequest) { r.Agent, r.SessionID = KindCodex, "" }},
		"queued for a plan": {req: func(r *TurnRequest) { r.Config.Mode = "plan" }},
		"other permissions": {req: func(r *TurnRequest) { r.Config.PermissionMode = PermissionApprovalRequired }},
	} {
		t.Run(name, func(t *testing.T) {
			h := steering(t, tc.adapter)
			waiting := h.queue(t, "b", tc.req)
			if _, err := h.SendQueued(waiting.TurnID, "phone"); !errors.Is(err, ErrInvalidTurn) {
				t.Fatalf("err = %v, want ErrInvalidTurn", err)
			}
			if len(h.adapter.steered) != 0 {
				t.Fatal("it was sent")
			}
			if got := h.saved.last().queued; len(got) != 1 || got[0].Steering || got[0].TurnID != waiting.TurnID {
				t.Fatalf("saved %+v, want it waiting", got)
			}
		})
	}
}

// Stop holds a message the agent hasn't read with the rest of the queue: it
// must not start once the user said stop.
func TestStopHoldsAnUnreadSteer(t *testing.T) {
	h := steering(t, nil)
	status, _ := h.steer(t, "answer")
	if err := h.Stop(h.first.TurnID); err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "an idle chat", func() bool { return h.ActiveChats() == 0 })
	testwait.For(t, "the queue saved", func() bool { return !h.saved.last().queued[0].Steering })
	if got := h.saved.last().queued; len(got) != 1 || !got[0].Held || got[0].TurnID != status.TurnID {
		t.Fatalf("saved %+v, want it held", got)
	}
	if len(h.adapter.turns) != 0 {
		t.Fatal("it ran after the stop")
	}
	if _, err := h.SendQueued(status.TurnID, "phone"); err != nil {
		t.Fatal(err)
	}
	if got := h.adapter.next(t); got.prompt != "answer" {
		t.Fatalf("send now ran %q", got.prompt)
	}
}

// Edit and Delete work while the agent can give a message back, and are
// refused as for a started turn when it can't.
func TestAnUnreadSteerCanBeTakenBack(t *testing.T) {
	for _, back := range []bool{true, false} {
		for name, act := range map[string]func(*steerHarness, string) error{
			"delete": func(h *steerHarness, id string) error { return h.RemoveQueued(id) },
			"edit":   func(h *steerHarness, id string) error { return h.EditQueued(id, "revised") },
		} {
			t.Run(name, func(t *testing.T) {
				h := steering(t, func(a *steeringAdapter) { a.back = back })
				status, _ := h.steer(t, "answer")
				err := act(h, status.TurnID)
				got := h.saved.last().queued
				switch {
				case !back:
					if !errors.Is(err, ErrNotQueued) || len(got) != 1 || !got[0].Steering {
						t.Fatalf("err %v, saved %+v; want it refused and still steering", err, got)
					}
				case err != nil:
					t.Fatal(err)
				case name == "delete" && len(got) != 0:
					t.Fatalf("saved %+v after the delete", got)
				case name == "edit" && (len(got) != 1 || got[0].Steering || got[0].Request.Prompt != "revised"):
					t.Fatalf("saved %+v after the edit, want it waiting", got)
				}
			})
		}
	}
}

// A restart can't tell whether a message sent into a turn was read, so it
// comes back held for the user to judge, not steering into nothing.
func TestARestartHoldsAnUnreadSteer(t *testing.T) {
	saved := &savedQueues{}
	adapter := newSteeringAdapter()
	m := NewManager(discard(), saved.hooks(), adapter)
	m.Restore(map[string][]StoredTurn{"claude:s1": {{TurnID: "t1", Steering: true, QueuedAt: time.UnixMilli(1000),
		Request: TurnRequest{ChatID: "claude:s1", SessionID: "s1", Cwd: t.TempDir(), Agent: KindClaude, Prompt: "answer"}}}})
	if got := saved.last().queued; len(got) != 1 || !got[0].Held || got[0].Steering {
		t.Fatalf("restored %+v, want it held", got)
	}
}
