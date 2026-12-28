package chatlive

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/testwait"
)

// droppingTurns is a turn that can drop its subscriber, and replays its
// history to the next one as the agent Manager does.
type droppingTurns struct {
	mu         sync.Mutex
	history    []agent.Event
	sub        chan agent.Event
	subscribed int
	gone       bool
}

func (d *droppingTurns) Subscribe(string) (<-chan agent.Event, func(), error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.subscribed++
	if d.gone {
		return nil, nil, errors.New("no such turn")
	}
	d.sub = make(chan agent.Event, len(d.history)+32)
	for _, e := range d.history {
		d.sub <- e
	}
	return d.sub, func() {}, nil
}

func (d *droppingTurns) emit(events ...agent.Event) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, e := range events {
		e.Seq = uint64(len(d.history) + 1)
		d.history = append(d.history, e)
		if d.sub != nil {
			d.sub <- e
		}
	}
}

// drop closes the subscriber, which misses events.
func (d *droppingTurns) drop(missed ...agent.Event) {
	d.mu.Lock()
	sub := d.sub
	d.sub = nil
	d.mu.Unlock()
	d.emit(missed...)
	close(sub)
}

func (d *droppingTurns) subscriptions() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.subscribed
}

func text(s string) agent.Event { return agent.Event{Kind: agent.EventText, Text: s} }

func asks(id string) agent.Event {
	return agent.Event{Kind: agent.EventApprovalRequested, Approval: &agent.Approval{CallID: id}}
}

func resolves(id string) agent.Event {
	return agent.Event{Kind: agent.EventApprovalResolved, Approval: &agent.Approval{CallID: id}}
}

// rejoinHarness relays a turn that has said "Hello"; heard is the attention
// raised since, as "kind call".
func rejoinHarness(t *testing.T) (turns *droppingTurns, capture *streamCapture, heard func() []string, ended func() bool) {
	t.Helper()
	m, _, capture, _ := streamHarness(t)
	turns = &droppingTurns{}
	m.turns = turns
	var mu sync.Mutex
	var kinds []string
	m.onAttention = func(a Attention) {
		mu.Lock()
		defer mu.Unlock()
		call := a.CallID
		if a.Approval != nil {
			call = a.Approval.CallID
		}
		kinds = append(kinds, strings.TrimSpace(string(a.Kind)+" "+call))
	}
	m.StreamTurn("claude:s1", "turn-1", "", nil)
	turns.emit(text("Hello"))
	testwait.For(t, "the first text", func() bool { return capture.last().Text == "Hello" })
	return turns, capture,
		func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(kinds) },
		func() bool { m.mu.Lock(); defer m.mu.Unlock(); return m.streaming["claude:s1"] == nil }
}

func TestARelayDroppedMidTurnCarriesOn(t *testing.T) {
	turns, capture, heard, ended := rejoinHarness(t)
	turns.drop(text(" there"), asks("old"), resolves("old"), asks("open"))
	testwait.For(t, "the text it missed", func() bool { return capture.last().Text == "Hello there" })
	testwait.For(t, "the open approval", func() bool { return len(heard()) == 1 })

	turns.drop(resolves("open"), text(", world"))
	testwait.For(t, "the text after a second drop", func() bool { return capture.last().Text == "Hello there, world" })
	if slices.ContainsFunc(capture.all(), func(s Streaming) bool { return s.Done }) {
		t.Fatal("the running turn was shown as done")
	}

	turns.emit(agent.Event{Kind: agent.EventTurnFinished})
	testwait.For(t, "the relay to end", ended)
	want := []string{string(AttentionApproval) + " open", string(AttentionResolved) + " open", string(AttentionFinished)}
	if got := heard(); !slices.Equal(got, want) {
		t.Fatalf("attention = %q, want %q", got, want)
	}
	if last := capture.last(); !last.Done || last.Text != "Hello there, world" {
		t.Fatalf("closing push = %+v", last)
	}
}

// Missing only an approval already settled leaves nothing to show, but the turn
// is still running.
func TestARelayThatMissedOnlyASettledApprovalCarriesOn(t *testing.T) {
	turns, capture, heard, ended := rejoinHarness(t)
	turns.drop(asks("old"), resolves("old"))
	testwait.For(t, "the relay to subscribe again or end", func() bool { return turns.subscriptions() == 2 || ended() })
	turns.emit(text(" again"))
	testwait.For(t, "the text after the drop", func() bool { return capture.last().Text == "Hello again" })
	if capture.last().Done || len(heard()) != 0 {
		t.Fatalf("last = %+v, attention = %q", capture.last(), heard())
	}
}

func TestARelayDroppedAsTheTurnEndsReportsHowItEnded(t *testing.T) {
	turns, capture, heard, ended := rejoinHarness(t)
	turns.drop(asks("unanswered"), agent.Event{Kind: agent.EventTurnFinished, Error: "stopped"})
	testwait.For(t, "the relay to end", ended)
	if got := heard(); !slices.Equal(got, []string{string(AttentionStopped)}) {
		t.Fatalf("attention = %q", got)
	}
	if last := capture.last(); !last.Done || last.StopReason != "stopped" {
		t.Fatalf("closing push = %+v", last)
	}
}

func TestARelayWhoseTurnIsGoneEnds(t *testing.T) {
	for name, gone := range map[string]bool{"forgotten": true, "nothing missed": false} {
		t.Run(name, func(t *testing.T) {
			turns, capture, _, ended := rejoinHarness(t)
			turns.mu.Lock()
			turns.gone = gone
			turns.mu.Unlock()
			turns.drop()
			testwait.For(t, "the relay to end", ended)
			if !capture.last().Done || turns.subscriptions() != 2 {
				t.Fatalf("last = %+v after %d subscriptions", capture.last(), turns.subscriptions())
			}
		})
	}
}
