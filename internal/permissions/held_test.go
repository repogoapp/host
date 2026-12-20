package permissions

import (
	"context"
	"errors"
	"testing"
	"time"
)

// fakeProbe answers what its fields say, counting calls.
type fakeProbe struct {
	calls  int
	answer bool
	err    error
}

func (f *fakeProbe) probe(context.Context, []string) (Granted, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	return Granted{IDAppControl: f.answer}, nil
}

func TestHeldKeepsAYes(t *testing.T) {
	f := &fakeProbe{answer: true}
	c := &heldCache{probe: f.probe}
	if !c.get([]string{"a", "b"}) {
		t.Fatal("first answer: want true")
	}
	f.answer = false
	if !c.get([]string{"a", "b"}) || f.calls != 1 {
		t.Fatalf("kept yes: got calls=%d, want the yes and one probe", f.calls)
	}
	if c.get([]string{"c"}) || f.calls != 2 {
		t.Fatalf("other apps: got calls=%d, want their own probe", f.calls)
	}
}

// A no just after a boot, then a yes: Held follows, and the first answer
// stays the no, so Watch still sees a grant the host didn't start with.
func TestHeldAsksANoAgainLater(t *testing.T) {
	now := time.Unix(1000, 0)
	f := &fakeProbe{answer: false}
	c := &heldCache{probe: f.probe, now: func() time.Time { return now }}
	if c.get(nil) {
		t.Fatal("no: want false")
	}
	f.answer = true
	if c.get(nil) || f.calls != 1 {
		t.Fatalf("within the wait: got calls=%d, want no new probe", f.calls)
	}
	now = now.Add(heldRetry)
	if !c.get(nil) || f.calls != 2 {
		t.Fatalf("after the wait: got calls=%d, want a new probe answering true", f.calls)
	}
	if c.first(nil) {
		t.Fatal("first answer: want the no it started with")
	}
}

func TestHeldRetriesAFailedProbe(t *testing.T) {
	now := time.Unix(1000, 0)
	f := &fakeProbe{err: errors.New("probe crashed")}
	c := &heldCache{probe: f.probe, now: func() time.Time { return now }}
	if c.get(nil) {
		t.Fatal("failed probe: want false")
	}
	f.err, f.answer = nil, true
	now = now.Add(heldRetry)
	if !c.get(nil) || f.calls != 2 {
		t.Fatalf("after the wait: got calls=%d, want a new probe answering true", f.calls)
	}
	if !c.first(nil) {
		t.Fatal("first answer: a failed probe isn't an answer; want the yes")
	}
}

func TestHeldWaitsLongerAfterEachNo(t *testing.T) {
	now := time.Unix(1000, 0)
	f := &fakeProbe{err: errors.New("probe crashed")}
	c := &heldCache{probe: f.probe, now: func() time.Time { return now }}
	wait := heldRetry
	for range 10 {
		c.get(nil)
		calls := f.calls
		now = now.Add(wait - time.Millisecond)
		if c.get(nil); f.calls != calls {
			t.Fatalf("asked again %v into a %v wait", wait-time.Millisecond, wait)
		}
		now = now.Add(time.Millisecond)
		wait = min(wait*2, heldRetryMax)
	}
	if wait != heldRetryMax {
		t.Fatalf("wait: got %v, want it capped at %v", wait, heldRetryMax)
	}
}
