package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/testwait"
)

func discard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// quiet is Hooks that hear nothing.
func quiet() Hooks {
	return Hooks{Session: func(TurnStatus) {}, Status: func(TurnStatus, ChatStatus, time.Time) {},
		SaveQueue: func(string, []StoredTurn) error { return nil }}
}

// blockingAdapter runs a turn until its context is cancelled.
type blockingAdapter struct{}

func (blockingAdapter) Kind() Kind       { return KindClaude }
func (blockingAdapter) Available() error { return nil }
func (blockingAdapter) Send(ctx context.Context, _ TurnRequest, _ TurnIO) (Result, error) {
	<-ctx.Done()
	return Result{}, ctx.Err()
}

// A client shows "queued" from the send reply, so the reply must say running
// for a turn that starts at once and queued only for one behind another.
func TestSendReportsRunningUnlessBehindAnotherTurn(t *testing.T) {
	m := NewManager(discard(), quiet(), blockingAdapter{})
	req := TurnRequest{ChatID: "claude:s1", Cwd: t.TempDir(), Agent: KindClaude, Prompt: "first"}

	first, err := m.Send(req)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop(first.TurnID)
	if first.State != StateRunning {
		t.Fatalf("first turn in an idle chat reported %q, want %q", first.State, StateRunning)
	}

	req.Prompt = "second"
	second, err := m.Send(req)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop(second.TurnID)
	if second.State != StateQueued {
		t.Fatalf("turn behind a running one reported %q, want %q", second.State, StateQueued)
	}
}

// askingAdapter blocks on one approval, then finishes.
type askingAdapter struct{}

func (askingAdapter) Kind() Kind       { return KindClaude }
func (askingAdapter) Available() error { return nil }
func (askingAdapter) Send(ctx context.Context, _ TurnRequest, io TurnIO) (Result, error) {
	_, err := io.Ask(ctx, Approval{CallID: "c1", Title: "Run ls"})
	return Result{}, err
}

// A device that starts listening late (voice) learns the prompt a turn is
// blocked on from turns.list, and it is gone once answered.
func TestTurnStatusCarriesPendingApproval(t *testing.T) {
	m := NewManager(discard(), quiet(), askingAdapter{})
	st, err := m.Send(TurnRequest{ChatID: "claude:s1", Cwd: t.TempDir(), Agent: KindClaude, Prompt: "go"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop(st.TurnID)

	pending := func() *Approval { got, _ := m.Status(st.TurnID); return got.Approval }
	testwait.For(t, "the approval", func() bool { return pending() != nil })
	if got := pending(); got.CallID != "c1" {
		t.Fatalf("pending approval = %+v", got)
	}
	if err := m.Respond(st.TurnID, "c1", json.RawMessage(`"allow"`)); err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "the answered approval to clear", func() bool { return pending() == nil })
}

// droppingAdapter asks once on a call it then drops, as Claude does when its
// MCP call times out, and keeps running.
type droppingAdapter struct{ dropped chan struct{} }

func (droppingAdapter) Kind() Kind       { return KindClaude }
func (droppingAdapter) Available() error { return nil }
func (a droppingAdapter) Send(ctx context.Context, _ TurnRequest, io TurnIO) (Result, error) {
	call, drop := context.WithCancel(ctx)
	go func() { <-a.dropped; drop() }()
	_, _ = io.Ask(call, Approval{CallID: "c1", Title: "Send this email?"})
	<-ctx.Done()
	return Result{}, ctx.Err()
}

// An approval nothing waits on any more leaves every device, so no card offers
// a tap that would answer nothing, while the turn carries on.
func TestDroppedApprovalIsWithdrawn(t *testing.T) {
	dropped := make(chan struct{})
	m := NewManager(discard(), quiet(), droppingAdapter{dropped})
	st, err := m.Send(TurnRequest{ChatID: "claude:s1", Cwd: t.TempDir(), Agent: KindClaude, Prompt: "go"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop(st.TurnID)
	events, unsub, err := m.Subscribe(st.TurnID)
	if err != nil {
		t.Fatal(err)
	}
	defer unsub()

	pending := func() *Approval { got, _ := m.Status(st.TurnID); return got.Approval }
	testwait.For(t, "the approval", func() bool { return pending() != nil })
	close(dropped)
	testwait.For(t, "the dropped approval to clear", func() bool { return pending() == nil })
	for e := range events {
		if e.Kind == EventApprovalResolved && e.Approval != nil && e.Approval.CallID == "c1" {
			break
		}
	}
	if got, _ := m.Status(st.TurnID); got.State != StateRunning {
		t.Fatalf("turn state = %q, want it still running", got.State)
	}
	if err := m.Respond(st.TurnID, "c1", json.RawMessage(`"allow-once"`)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("answering the dropped approval: err = %v, want ErrNotFound", err)
	}
}

// A queued turn's prompt can change while it waits and keeps its place; once
// it has started the edit is refused, so a late edit never re-runs a turn.
func TestEditQueuedChangesAWaitingTurnAndRefusesAStartedOne(t *testing.T) {
	saved := &savedQueues{}
	m := NewManager(discard(), saved.hooks(), blockingAdapter{})
	req := TurnRequest{ChatID: "claude:s1", Cwd: t.TempDir(), Agent: KindClaude, Prompt: "first"}

	first, err := m.Send(req)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop(first.TurnID)
	req.Prompt = "second"
	second, err := m.Send(req)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop(second.TurnID)
	req.Prompt = "third"
	third, err := m.Send(req)
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop(third.TurnID)

	if err := m.EditQueued(second.TurnID, "second, revised"); err != nil {
		t.Fatal(err)
	}
	last := saved.last().queued
	if len(last) != 2 || last[0].TurnID != second.TurnID || last[0].Request.Prompt != "second, revised" {
		t.Fatalf("queue after the edit = %+v, want the revised turn first", last)
	}
	if st, _ := m.Status(second.TurnID); st.Prompt != "second, revised" {
		t.Fatalf("status prompt after the edit = %q: watchers are shown the old words", st.Prompt)
	}
	if err := m.EditQueued(first.TurnID, "too late"); !errors.Is(err, ErrNotQueued) {
		t.Fatalf("editing the running turn: err = %v, want ErrNotQueued", err)
	}
	if err := m.EditQueued(second.TurnID, " "); !errors.Is(err, ErrInvalidTurn) {
		t.Fatalf("empty prompt: err = %v, want ErrInvalidTurn", err)
	}
	if err := m.EditQueued("missing", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown turn: err = %v, want ErrNotFound", err)
	}
}

// steeringAdapter runs a turn until cancelled and takes steered input unless
// it refuses, as Codex does in plan mode.
type steeringAdapter struct {
	blockingAdapter
	refuse  bool
	steered chan string
}

func (a steeringAdapter) Steer(_ context.Context, turnID string, req TurnRequest) error {
	if a.refuse {
		return errors.New("no active turn to steer")
	}
	a.steered <- turnID + ":" + req.Prompt
	return nil
}

// A steer that did not land must queue and say so: the phone shows the
// message as sent into the turn only when steered is true.
func TestSteerJoinsTheRunningTurnOrQueues(t *testing.T) {
	for _, refuse := range []bool{false, true} {
		adapter := steeringAdapter{refuse: refuse, steered: make(chan string, 1)}
		m := NewManager(discard(), quiet(), adapter)
		req := TurnRequest{ChatID: "claude:s1", Cwd: t.TempDir(), Agent: KindClaude, Prompt: "first"}

		first, steered, err := m.Steer(req)
		if err != nil || steered || first.State != StateRunning {
			t.Fatalf("steer into an idle chat: %#v steered=%v: %v", first, steered, err)
		}
		req.Prompt = "answer"
		second, steered, err := m.Steer(req)
		if err != nil {
			t.Fatal(err)
		}
		if refuse {
			if steered || second.State != StateQueued || second.TurnID == first.TurnID {
				t.Fatalf("refused steer %#v steered=%v, want a queued turn", second, steered)
			}
		} else {
			if !steered || second.TurnID != first.TurnID {
				t.Fatalf("steer %#v steered=%v, want the running turn", second, steered)
			}
			if got := <-adapter.steered; got != first.TurnID+":answer" {
				t.Fatalf("adapter steered %q", got)
			}
		}
		m.Stop(second.TurnID)
		m.Stop(first.TurnID)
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

// joiningAdapter runs turns until stopped, and keeps the Manager's adopt so a
// test can start a turn as the agent would by itself.
type joiningAdapter struct {
	blockingAdapter
	adopt  *func(chatID, cwd string)
	joined chan string
}

func (a joiningAdapter) OwnTurns(adopt func(chatID, cwd string)) { *a.adopt = adopt }
func (a joiningAdapter) Join(ctx context.Context, native string, io TurnIO) (Result, error) {
	if a.joined != nil {
		a.joined <- native
	}
	io.Session("own", "")
	<-ctx.Done()
	return Result{}, ctx.Err()
}

// A turn the agent starts by itself runs as the Manager's: it has an id, holds
// a send in the queue behind it, and Stop on the chat ends it and holds the send.
func TestAdoptedTurnQueuesSendsAndStops(t *testing.T) {
	var adopt func(chatID, cwd string)
	sessions := make(chan TurnStatus, 4)
	hooks := quiet()
	hooks.Session = func(st TurnStatus) { sessions <- st }
	m := NewManager(discard(), hooks, joiningAdapter{adopt: &adopt})
	cwd := t.TempDir()

	adopt("claude:own", cwd)
	own := <-sessions
	if own.ChatID != "claude:own" || own.TurnID == "" {
		t.Fatalf("adopted turn %#v", own)
	}
	adopt("claude:own", cwd)
	if n := len(m.List()); n != 1 {
		t.Fatalf("adopting a running chat again made %d turns", n)
	}

	next, err := m.Send(TurnRequest{ChatID: "claude:own", Cwd: cwd, Agent: KindClaude, Prompt: "after"})
	if err != nil || next.State != StateQueued {
		t.Fatalf("send behind the adopted turn: %#v: %v", next, err)
	}
	if err := m.StopChat("claude:own"); err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "the adopted turn to stop", func() bool { return m.ActiveChats() == 0 })
	if status, _ := m.Status(own.TurnID); status.State != StateStopped {
		t.Fatalf("adopted turn %s, want stopped", status.State)
	}
	// The stop holds the send behind it until Send Now.
	if status, _ := m.Status(next.TurnID); status.State != StateQueued {
		t.Fatalf("queued turn %s after the stop, want queued", status.State)
	}
	if _, err := m.SendQueued(next.TurnID, "phone"); err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "the queued turn to start", func() bool {
		status, _ := m.Status(next.TurnID)
		return status.State == StateRunning
	})
	// Send Now makes its device the turn's sender, which its alerts go to.
	if status, _ := m.Status(next.TurnID); status.Device != "phone" {
		t.Fatalf("queued turn's sender %q, want phone", status.Device)
	}
	m.Stop(next.TurnID)

	if err := m.StopChat("claude:idle"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("idle chat: %v, want ErrNotFound", err)
	}
}

// Stopping a chat stops the chats its agent started, their queued turns
// included, and leaves every other chat running. A parent with nothing of its
// own running still stops its children.
func TestStopChatStopsItsChildChats(t *testing.T) {
	m := NewManager(discard(), quiet(), blockingAdapter{})
	cwd := t.TempDir()
	send := func(chatID, parent string) TurnStatus {
		t.Helper()
		st, err := m.Send(TurnRequest{ChatID: chatID, Cwd: cwd, Agent: KindClaude, Prompt: "go", Parent: parent})
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	parent := send("claude:parent", "")
	child := send("claude:child", "claude:parent")
	childNext := send("claude:child", "claude:parent")
	stranger := send("claude:stranger", "")
	defer m.Stop(stranger.TurnID)
	if childNext.State != StateQueued {
		t.Fatalf("second child turn %s, want queued", childNext.State)
	}

	if err := m.StopChat("claude:parent"); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]string{"parent": parent.TurnID, "child": child.TurnID, "queued child": childNext.TurnID} {
		testwait.For(t, name+" to stop", func() bool {
			st, _ := m.Status(id)
			return st.State == StateStopped
		})
	}
	if st, _ := m.Status(stranger.TurnID); st.State != StateRunning {
		t.Fatalf("unrelated chat %s, want still running", st.State)
	}

	orphan := send("claude:child2", "claude:idle-parent")
	if err := m.StopChat("claude:idle-parent"); err != nil {
		t.Fatalf("parent with only a child running: %v, want nil", err)
	}
	testwait.For(t, "the idle parent's child to stop", func() bool {
		st, _ := m.Status(orphan.TurnID)
		return st.State == StateStopped
	})
}

// The prompt bar stops by turn id: stopping the parent's running turn stops
// its child chats too, and a queued parent turn dropped from the queue does not.
func TestStopTurnStopsItsChildChats(t *testing.T) {
	m := NewManager(discard(), quiet(), blockingAdapter{})
	cwd := t.TempDir()
	send := func(chatID, parent string) TurnStatus {
		t.Helper()
		st, err := m.Send(TurnRequest{ChatID: chatID, Cwd: cwd, Agent: KindClaude, Prompt: "go", Parent: parent})
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	parent := send("claude:parent", "")
	parentNext := send("claude:parent", "")
	child := send("claude:child", "claude:parent")
	grandchild := send("claude:grandchild", "claude:child")
	defer m.Stop(parent.TurnID)
	for name, id := range map[string]string{"parent": parent.TurnID, "child": child.TurnID, "grandchild": grandchild.TurnID} {
		testwait.For(t, name+" to start", func() bool {
			st, _ := m.Status(id)
			return st.State == StateRunning
		})
	}

	if err := m.RemoveQueued(parentNext.TurnID); err != nil {
		t.Fatal(err)
	}
	if st, _ := m.Status(child.TurnID); st.State != StateRunning {
		t.Fatalf("child %s after dropping a queued parent turn, want running", st.State)
	}

	if err := m.Stop(parent.TurnID); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]string{"parent": parent.TurnID, "child": child.TurnID, "grandchild": grandchild.TurnID} {
		testwait.For(t, name+" to stop", func() bool {
			st, _ := m.Status(id)
			return st.State == StateStopped
		})
	}
}

// replyingAdapter says something, calls a tool, answers, then finishes once
// release closes.
type replyingAdapter struct{ release chan struct{} }

func (replyingAdapter) Kind() Kind       { return KindClaude }
func (replyingAdapter) Available() error { return nil }
func (a replyingAdapter) Send(ctx context.Context, _ TurnRequest, io TurnIO) (Result, error) {
	io.Emit(Event{Kind: EventText, Text: "Looking."})
	io.Emit(Event{Kind: EventToolCall})
	io.Emit(Event{Kind: EventToolResult})
	io.Emit(Event{Kind: EventText, Text: "Found "})
	io.Emit(Event{Kind: EventText, Text: "it."})
	select {
	case <-a.release:
		return Result{}, nil
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
}

// Wait returns at its deadline with the turn still running, and once the turn
// ends with the agent's last message: the text after its last tool call.
func TestWaitReturnsTheLastMessageWhenTheTurnEnds(t *testing.T) {
	release := make(chan struct{})
	m := NewManager(discard(), quiet(), replyingAdapter{release: release})
	st, err := m.Send(TurnRequest{ChatID: "claude:s1", Cwd: t.TempDir(), Agent: KindClaude, Prompt: "find it"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop(st.TurnID)

	expired, cancel := context.WithCancel(t.Context())
	cancel()
	status, _, err := m.Wait(expired, st.TurnID)
	if err != nil || status.EndedAt != nil {
		t.Fatalf("a wait past its deadline: ended %v, err %v; want the turn still running", status.EndedAt, err)
	}

	close(release)
	status, reply, err := m.Wait(t.Context(), st.TurnID)
	if err != nil || status.State != StateDone || reply != "Found it." {
		t.Fatalf("Wait = %q, %q, %v; want done with the last message", status.State, reply, err)
	}
	if _, _, err := m.Wait(t.Context(), "no-such-turn"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("waiting on an unknown turn: %v, want ErrNotFound", err)
	}
}

// openingAdapter opens a new conversation running model, then waits.
type openingAdapter struct{ model string }

func (openingAdapter) Kind() Kind       { return KindCodex }
func (openingAdapter) Available() error { return nil }
func (a openingAdapter) Send(ctx context.Context, _ TurnRequest, io TurnIO) (Result, error) {
	io.Session("t1", a.model)
	<-ctx.Done()
	return Result{}, ctx.Err()
}

// A chat sent with the CLI's default model, or an alias, names the model the
// agent runs from the status its row is first written with.
func TestSessionModelFillsTheDefault(t *testing.T) {
	for _, tc := range []struct{ requested, want string }{{"", "gpt-6-astra"}, {"gpt-6", "gpt-6-astra"}} {
		statuses := make(chan TurnStatus, 8)
		hooks := quiet()
		hooks.Status = func(st TurnStatus, _ ChatStatus, _ time.Time) { statuses <- st }
		m := NewManager(discard(), hooks, openingAdapter{model: "gpt-6-astra"})
		st, err := m.Send(TurnRequest{ChatID: "codex:new", Cwd: t.TempDir(), Agent: KindCodex, Prompt: "hi",
			Config: TurnConfig{Model: tc.requested}})
		if err != nil {
			t.Fatal(err)
		}
		first := <-statuses
		if first.SessionID != "t1" || first.Model != tc.want {
			t.Fatalf("requested %q: first status %q model %q, want t1 with %q", tc.requested, first.SessionID, first.Model, tc.want)
		}
		m.Stop(st.TurnID)
	}
}

// lateModelAdapter opens the conversation, then learns its model, as Claude
// and ACP agents do once the turn's settings are applied.
type lateModelAdapter struct{}

func (lateModelAdapter) Kind() Kind       { return KindClaude }
func (lateModelAdapter) Available() error { return nil }
func (lateModelAdapter) Send(ctx context.Context, _ TurnRequest, io TurnIO) (Result, error) {
	io.Session("s1", "")
	io.Session("s1", "claude-opus-5-5")
	<-ctx.Done()
	return Result{}, ctx.Err()
}

// A model learned after the session opened reaches the chat row, replacing
// the alias the device asked for.
func TestLateSessionModelUpdatesTheStatus(t *testing.T) {
	statuses := make(chan TurnStatus, 8)
	hooks := quiet()
	hooks.Status = func(st TurnStatus, _ ChatStatus, _ time.Time) { statuses <- st }
	m := NewManager(discard(), hooks, lateModelAdapter{})
	st, err := m.Send(TurnRequest{ChatID: "claude:new", Cwd: t.TempDir(), Agent: KindClaude, Prompt: "hi", Config: TurnConfig{Model: "opus"}})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Stop(st.TurnID)
	if first := <-statuses; first.Model != "opus" {
		t.Fatalf("first status model %q, want the alias asked for", first.Model)
	}
	if second := <-statuses; second.SessionID != "s1" || second.Model != "claude-opus-5-5" {
		t.Fatalf("second status %q model %q, want s1 with claude-opus-5-5", second.SessionID, second.Model)
	}
}

// A send into a known chat reaches its watchers before the chat reads as
// working; one with no words after it. Either is announced once, though the
// agent names the session again as it opens.
func TestSessionOrderForKnownChat(t *testing.T) {
	file := []Attachment{{Name: "shot.png", MimeType: "image/png", Path: "/tmp/shot.png"}}
	for name, tc := range map[string]struct{ prompt, want string }{
		"words and a file": {"hi", "session working"},
		"a file alone":     {"", "working session"},
	} {
		t.Run(name, func(t *testing.T) {
			var heard []string
			opened := make(chan struct{})
			hooks := quiet()
			hooks.Session = func(st TurnStatus) {
				if st.Prompt != tc.prompt || len(st.Attachments) != 1 || st.StartedAt == nil {
					t.Errorf("announced %+v, want the message of a started turn", st)
				}
				heard = append(heard, "session")
			}
			hooks.Status = func(st TurnStatus, status ChatStatus, _ time.Time) {
				if status == ChatWorking && !slices.Contains(heard, "working") {
					heard = append(heard, "working")
				}
				if st.Model != "" && st.State == StateRunning {
					close(opened)
				}
			}
			m := NewManager(discard(), hooks, lateModelAdapter{})
			st, err := m.Send(TurnRequest{ChatID: "claude:s1", SessionID: "s1", Cwd: t.TempDir(),
				Agent: KindClaude, Prompt: tc.prompt, Attachments: file})
			if err != nil {
				t.Fatal(err)
			}
			defer m.Stop(st.TurnID)
			select {
			case <-opened:
			case <-time.After(testwait.Timeout):
				t.Fatal("the agent never opened")
			}
			if got := strings.Join(heard, " "); got != tc.want {
				t.Errorf("heard %q, want %q", got, tc.want)
			}
		})
	}
}

// endingAdapter ends its turn at once with result.
type endingAdapter struct {
	blockingAdapter
	result Result
}

func (a endingAdapter) Send(context.Context, TurnRequest, TurnIO) (Result, error) {
	return a.result, nil
}

func TestHandedOffResultMarksFinishedEvent(t *testing.T) {
	for reason, want := range map[string]bool{StopHandedOff: true, "end_turn": false} {
		m := NewManager(discard(), quiet(), endingAdapter{result: Result{StopReason: reason}})
		st, err := m.Send(TurnRequest{ChatID: "claude:s1", SessionID: "s1", Cwd: t.TempDir(), Agent: KindClaude, Prompt: "hi"})
		if err != nil {
			t.Fatal(err)
		}
		events, _, err := m.Subscribe(st.TurnID)
		if err != nil {
			t.Fatal(err)
		}
		var last Event
		for e := range events {
			last = e
		}
		if last.Kind != EventTurnFinished || last.HandedOff != want {
			t.Errorf("%q ended with %+v, want handed off %t", reason, last, want)
		}
	}
}

type reportingAdapter struct {
	blockingAdapter
	report string
}

func (a reportingAdapter) Send(_ context.Context, req TurnRequest, io TurnIO) (Result, error) {
	if a.report == "" {
		return Result{}, errors.New("startup failed")
	}
	if err := io.Session(a.report, ""); err != nil {
		return Result{}, err
	}
	if err := io.Session(a.report, "chosen-model"); err != nil {
		return Result{}, err
	}
	io.Emit(Event{Kind: EventText, Text: req.ChatID})
	return Result{SessionID: a.report}, nil
}

func TestSwitchOrdinaryAdapter(t *testing.T) {
	a := reportingAdapter{report: "chosen"}
	m := NewManager(discard(), quiet(), a)
	req := TurnRequest{ChatID: "codex:first", Agent: a.Kind(), Cwd: t.TempDir(), Prompt: "go"}
	for _, resume := range []string{"", a.report} {
		req.SessionID = resume
		var reserved string
		status, err := m.SendSwitch(t.Context(), req, func(id, turn string) error {
			if id != a.report || turn == "" || reserved != "" {
				return errors.New("unexpected reservation")
			}
			reserved = turn
			return nil
		})
		if err != nil || status.TurnID != reserved {
			t.Fatal(status, err)
		}
		done, text, err := m.Wait(t.Context(), status.TurnID)
		if err != nil || done.ChatID != req.ChatID || done.SessionID != a.report || done.Model != "chosen-model" || text == req.ChatID || resume != "" && text != ChatID(a.Kind(), resume) {
			t.Fatal(done, text, err)
		}
		testwait.For(t, "settled turn", func() bool { return m.ActiveChats() == 0 })
	}
}

func TestSwitchRejectsBeforeDispatch(t *testing.T) {
	a := reportingAdapter{report: "chosen"}
	m := NewManager(discard(), quiet(), a)
	req := TurnRequest{ChatID: "codex:first", Agent: a.Kind(), Cwd: t.TempDir(), Prompt: "go"}
	rejected := errors.New("reservation failed")
	reject := func(string, string) error { return rejected }
	if _, err := m.SendSwitch(t.Context(), req, reject); !errors.Is(err, rejected) {
		t.Fatal(err)
	}
	req.SessionID = "different"
	if _, err := m.SendSwitch(t.Context(), req, reject); !errors.Is(err, ErrInvalidTurn) || len(m.List()) != 0 {
		t.Fatal(err)
	}
	m = NewManager(discard(), quiet(), reportingAdapter{})
	if _, err := m.SendSwitch(t.Context(), req, reject); err == nil || err.Error() != "startup failed" || len(m.List()) != 0 {
		t.Fatal(err)
	}
}

type pausedAdapter struct {
	blockingAdapter
	opening chan struct{}
	release chan struct{}
}

func (a pausedAdapter) Send(ctx context.Context, req TurnRequest, io TurnIO) (Result, error) {
	close(a.opening)
	select {
	case <-a.release:
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
	if err := io.ReportSession("chosen", ""); err != nil {
		return Result{}, err
	}
	return a.blockingAdapter.Send(ctx, req, io)
}

func TestSwitchDisconnectOnlyCancelsOpening(t *testing.T) {
	for _, before := range []bool{true, false} {
		a := pausedAdapter{opening: make(chan struct{}), release: make(chan struct{})}
		m := NewManager(discard(), quiet(), a)
		ctx, cancel := context.WithCancel(t.Context())
		req := TurnRequest{ChatID: "codex:first", Agent: a.Kind(), Cwd: t.TempDir(), Prompt: "go"}
		done := make(chan error, 1)
		var status TurnStatus
		go func() {
			var err error
			status, err = m.SendSwitch(ctx, req, func(string, string) error { return nil })
			done <- err
		}()
		<-a.opening
		if before {
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) || len(m.List()) != 0 {
				t.Fatal(err)
			}
			continue
		}
		close(a.release)
		err := <-done
		cancel()
		if err != nil || status.State != StateRunning || status.SessionID != "chosen" {
			t.Fatal(status, err)
		}
		if err := m.Stop(status.TurnID); err != nil {
			t.Fatal(err)
		}
		st, _, err := m.Wait(t.Context(), status.TurnID)
		if err != nil || st.State != StateStopped {
			t.Fatal(st, err)
		}
	}
}

func TestAdoptSwitchedSession(t *testing.T) {
	var adopt func(string, string)
	joined := make(chan string, 1)
	sessions := make(chan TurnStatus, 1)
	hooks := quiet()
	hooks.Session = func(st TurnStatus) { sessions <- st }
	hooks.HookAlias = func(native string) string {
		if native == "claude:own" {
			return "codex:first"
		}
		return ""
	}
	m := NewManager(discard(), hooks, joiningAdapter{adopt: &adopt, joined: joined})
	cwd := t.TempDir()
	adopt("claude:closed", cwd)
	if m.ActiveChats() != 0 {
		t.Fatal("adopted a closed session")
	}
	adopt("claude:own", cwd)
	if got := <-joined; got != "claude:own" {
		t.Fatalf("joined %q", got)
	}
	if st := <-sessions; st.ChatID != "codex:first" || st.SessionID != "own" || st.Agent != KindClaude {
		t.Fatalf("adopted %+v", st)
	}
	if err := m.StopChat("codex:first"); err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "adopted turn to stop", func() bool { return m.ActiveChats() == 0 })
}
