package agentusage

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/testwait"
)

// fixture answers with whatever reading it holds and counts the calls;
// gate, when set, holds each answer until it is closed.
type fixture struct {
	mu    sync.Mutex
	calls int
	next  Usage
	last  Usage
	gate  chan struct{}
	done  chan struct{}
}

func (*fixture) Kind() agent.Kind { return "fixture" }
func (*fixture) Name() string     { return "Fixture" }

func (f *fixture) Usage(_ context.Context, last Usage) Usage {
	f.mu.Lock()
	f.calls++
	f.last = last
	gate, next, done := f.gate, f.next, f.done
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	if done != nil {
		defer func() { done <- struct{}{} }()
	}
	return next
}

// A reading is cached for the TTL and stamped with its agent; a failed read
// is handed the last good one to fall back on.
func TestServiceCachesAndKeepsTheLastGoodReading(t *testing.T) {
	f := &fixture{next: Usage{Available: true, CapturedAtMS: 1, Windows: []Window{{ID: "w"}}}}
	s := New(f)
	got := s.One(t.Context(), "fixture", false)
	if got.Agent != "fixture" || got.Name != "Fixture" || f.calls != 1 {
		t.Fatalf("first = %+v after %d calls", got, f.calls)
	}
	s.One(t.Context(), "fixture", false)
	if f.calls != 1 {
		t.Fatal("fresh reading not cached")
	}

	delete(s.fresh, "fixture")
	f.next = Usage{}
	if got := s.One(t.Context(), "fixture", false); got.Available {
		t.Fatalf("failed read = %+v", got)
	}
	if f.last.CapturedAtMS != 1 || len(f.last.Windows) != 1 {
		t.Fatalf("provider was handed %+v, want the last good reading", f.last)
	}
}

// Past the TTL the old reading answers at once, one read runs behind it, and
// its answer serves the next call.
func TestServiceAnswersStaleAndRefreshesBehind(t *testing.T) {
	f := &fixture{next: Usage{Available: true, CapturedAtMS: 1, Windows: []Window{{ID: "w"}}}}
	s := New(f)
	s.One(t.Context(), "fixture", false)
	s.fresh["fixture"] = cached{usage: s.fresh["fixture"].usage, at: time.Now().Add(-2 * ttl)}

	gate, done := make(chan struct{}), make(chan struct{}, 1)
	f.mu.Lock()
	f.next = Usage{Available: true, CapturedAtMS: 2, Windows: []Window{{ID: "w"}}}
	f.gate, f.done = gate, done
	f.mu.Unlock()

	if got := s.One(t.Context(), "fixture", false); got.CapturedAtMS != 1 {
		t.Fatalf("stale call = %+v, want the old reading at once", got)
	}
	if got := s.One(t.Context(), "fixture", false); got.CapturedAtMS != 1 {
		t.Fatalf("second stale call = %+v", got)
	}
	close(gate)
	<-done
	// The read stores its answer just after the provider returns.
	testwait.For(t, "the refreshed reading", func() bool {
		return s.One(t.Context(), "fixture", false).CapturedAtMS == 2
	})
	f.mu.Lock()
	calls := f.calls
	f.mu.Unlock()
	if got := s.One(t.Context(), "fixture", false); got.CapturedAtMS != 2 || calls != 2 {
		t.Fatalf("after refresh = %+v, %d calls, want the new reading from one read", got, calls)
	}
}

// A read begun before an invalidation never stores its older answer.
func TestServiceDropsAReadOlderThanAReset(t *testing.T) {
	f := &fixture{next: Usage{Available: true, CapturedAtMS: 1, Windows: []Window{{ID: "w"}}}}
	s := New(f)
	gate, done := make(chan struct{}), make(chan struct{}, 1)
	f.gate, f.done = gate, done
	returned := make(chan struct{})
	go func() {
		s.One(context.Background(), "fixture", false)
		close(returned)
	}()
	testwait.For(t, "the read to start", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.calls == 1
	})
	s.mu.Lock()
	delete(s.fresh, "fixture")
	s.generation["fixture"]++
	s.mu.Unlock()
	close(gate)
	<-done
	// One stores its answer, if it keeps it, before it returns.
	<-returned
	s.mu.Lock()
	_, stored := s.fresh["fixture"]
	s.mu.Unlock()
	if stored {
		t.Fatal("a read from before the reset was cached")
	}
}

// onDemand is a fixture read only when the limits are open.
type onDemand struct{ fixture }

func (*onDemand) OnDemand() {}

// An on-demand agent is never read behind a chat's ring: only an open read
// runs it, and that waits for its numbers of now rather than the old ones.
func TestOnDemandReadsOnlyWhenOpen(t *testing.T) {
	f := &onDemand{fixture{next: Usage{Available: true, CapturedAtMS: 1, Windows: []Window{{ID: "w"}}}}}
	s := New(f)
	if got := s.One(t.Context(), "fixture", false); got.Available || got.Name != "Fixture" || f.calls != 0 {
		t.Fatalf("closed before any read = %+v after %d calls", got, f.calls)
	}
	if got := s.One(t.Context(), "fixture", true); got.CapturedAtMS != 1 || f.calls != 1 {
		t.Fatalf("open = %+v after %d calls", got, f.calls)
	}

	s.fresh["fixture"] = cached{usage: s.fresh["fixture"].usage, at: time.Now().Add(-2 * ttl)}
	f.next = Usage{Available: true, CapturedAtMS: 2, Windows: []Window{{ID: "w"}}}
	if got := s.One(t.Context(), "fixture", false); got.CapturedAtMS != 1 || f.calls != 1 {
		t.Fatalf("closed and stale = %+v after %d calls", got, f.calls)
	}
	if got := s.One(t.Context(), "fixture", true); got.CapturedAtMS != 2 || f.calls != 2 {
		t.Fatalf("open and stale = %+v after %d calls", got, f.calls)
	}
}

// The read at start fills a chat's ring for an on-demand agent, and leaves the
// others to their first call.
func TestReadOnDemandFillsTheRing(t *testing.T) {
	reading := Usage{Available: true, CapturedAtMS: 1, Windows: []Window{{ID: "w"}}}
	f := &onDemand{fixture{next: reading}}
	s := New(f)
	s.ReadOnDemand(t.Context())
	if got := s.One(t.Context(), "fixture", false); got.CapturedAtMS != 1 || f.calls != 1 {
		t.Fatalf("closed after the start read = %+v after %d calls", got, f.calls)
	}

	plain := &fixture{next: reading}
	New(plain).ReadOnDemand(t.Context())
	if plain.calls != 0 {
		t.Fatalf("an ordinary agent was read %d times at start", plain.calls)
	}
}
