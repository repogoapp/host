package approvals

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
)

// countingSink counts the events sent to everyone.
type countingSink struct{ n atomic.Int32 }

func (c *countingSink) To(device.ID, emit.Event) error { return nil }
func (c *countingSink) All(emit.Event)                 { c.n.Add(1) }

func newService(t *testing.T) (*Service, *countingSink, chan Approval) {
	t.Helper()
	sink := &countingSink{}
	notified := make(chan Approval, 4)
	return New(Config{Events: sink, Notify: func(a Approval) { notified <- a }}), sink, notified
}

// ask runs Ask in the background and answers the approval the phone saw.
func ask(s *Service, notified chan Approval, wait time.Duration) (Approval, chan Decision) {
	got := make(chan Decision, 1)
	go func() { got <- s.Ask(context.Background(), Approval{Title: "Ring Ada?", Asker: "Claude"}, wait) }()
	return <-notified, got
}

func TestAllowAndDeny(t *testing.T) {
	s, sink, notified := newService(t)
	for allow, want := range map[bool]Decision{true: Allowed, false: Denied} {
		a, got := ask(s, notified, time.Minute)
		if list := s.List(); len(list) != 1 || list[0].ID != a.ID || list[0].Title != "Ring Ada?" {
			t.Fatalf("list %+v", list)
		}
		if d, err := s.Answer(a.ID, allow); err != nil || d != want {
			t.Fatalf("answer: %v %v", d, err)
		}
		if d := <-got; d != want {
			t.Fatalf("asker got %v, want %v", d, want)
		}
		if len(s.List()) != 0 {
			t.Fatal("a decided approval is still open")
		}
	}
	if n := sink.n.Load(); n != 4 {
		t.Fatalf("%d changed events, want an open and a decide each", n)
	}
}

// A retried tap gets the first decision; a second, different tap can't change it.
func TestFirstAnswerWins(t *testing.T) {
	s, _, notified := newService(t)
	a, got := ask(s, notified, time.Minute)
	var wg sync.WaitGroup
	decisions := make([]Decision, 8)
	for i := range decisions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			decisions[i], _ = s.Answer(a.ID, i%2 == 0)
		}()
	}
	wg.Wait()
	first := <-got
	for _, d := range decisions {
		if d != first {
			t.Fatalf("answers %v disagree with %v", decisions, first)
		}
	}
}

func TestExpiresAndCancels(t *testing.T) {
	s, _, notified := newService(t)
	_, got := ask(s, notified, 20*time.Millisecond)
	if d := <-got; d != Expired {
		t.Fatalf("an unanswered approval ended %v", d)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan Decision, 1)
	go func() { done <- s.Ask(ctx, Approval{Title: "x"}, time.Minute) }()
	a := <-notified
	cancel()
	if d := <-done; d != Cancelled {
		t.Fatalf("a cancelled asker got %v", d)
	}
	if d, err := s.Answer(a.ID, true); err != nil || d != Cancelled {
		t.Fatalf("an Allow after the asker left: %v %v", d, err)
	}
}

// An Allow that lands after the expiry, before the timer ran, is Expired.
func TestAllowAfterExpiryIsExpired(t *testing.T) {
	s, _, notified := newService(t)
	now := time.Now()
	s.now = func() time.Time { return now }
	a, got := ask(s, notified, time.Minute)
	s.mu.Lock()
	now = now.Add(2 * time.Minute)
	s.mu.Unlock()
	if d, _ := s.Answer(a.ID, true); d != Expired {
		t.Fatalf("a late Allow was %v", d)
	}
	if d := <-got; d != Expired {
		t.Fatalf("asker got %v", d)
	}
}

func TestUnknownApproval(t *testing.T) {
	s, _, _ := newService(t)
	if _, err := s.Answer("apr_nope", true); err != ErrNotFound {
		t.Fatalf("answer of an unknown approval: %v", err)
	}
}

// One asker keeps at most maxOpenPerAsker open: the next is Busy at once and
// never reaches the phones; another asker still gets through.
func TestOneAskerCantBuryThePhones(t *testing.T) {
	s, _, notified := newService(t)
	for range maxOpenPerAsker {
		go s.Ask(context.Background(), Approval{Title: "x", From: "app-1"}, time.Minute)
		<-notified
	}
	if d := s.Ask(context.Background(), Approval{Title: "x", From: "app-1"}, time.Minute); d != Busy {
		t.Fatalf("one over the cap got %v", d)
	}
	go s.Ask(context.Background(), Approval{Title: "x", From: "app-2"}, time.Minute)
	select {
	case <-notified:
	case <-time.After(time.Second):
		t.Fatal("another asker was held back")
	}
}
