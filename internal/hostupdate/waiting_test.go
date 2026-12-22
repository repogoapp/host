package hostupdate

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/release"
	"github.com/repogoapp/host/internal/testwait"
)

// waitingUpdater is a host the app replaced with 0.2.0 while terminals are open.
func waitingUpdater(t *testing.T, terminals *atomic.Int32, live *atomic.Bool) (*Updater, chan struct{}) {
	t.Helper()
	every := waitForIdle
	waitForIdle = 5 * time.Millisecond
	t.Cleanup(func() { waitForIdle = every })
	restarted := make(chan struct{}, 1)
	u := New(Deps{
		Version: "0.1.0", Turns: &turns{},
		Latest: func(context.Context) (release.Manifest, error) {
			t.Error("asked the feed")
			return release.Manifest{}, nil
		},
		Terminals: func() int { return int(terminals.Load()) }, Actions: func() int { return 0 },
		Live: live.Load, Restart: func() { restarted <- struct{}{} },
		Handoff: func(context.Context) error { t.Error("handed off an update already in place"); return nil },
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go u.Replaced(ctx, "0.2.0")
	testwait.For(t, "the host to know it was replaced", func() bool { return u.Waiting() != nil })
	return u, restarted
}

func stillServing(t *testing.T, restarted chan struct{}) {
	t.Helper()
	select {
	case <-restarted:
		t.Fatal("restarted over running work")
	case <-time.After(restartDelay + 200*time.Millisecond):
	}
}

func restarts(t *testing.T, restarted chan struct{}) {
	t.Helper()
	select {
	case <-restarted:
	case <-time.After(restartDelay + 2*time.Second):
		t.Fatal("no restart")
	}
}

func TestReplacedHostRestartsOnceWorkEnds(t *testing.T) {
	var terminals atomic.Int32
	var live atomic.Bool
	terminals.Store(1)
	live.Store(true)
	u, restarted := waitingUpdater(t, &terminals, &live)
	if w := u.Waiting(); w.To != "0.2.0" || w.Busy.Terminals != 1 || !w.Live {
		t.Fatalf("waiting %+v, want 0.2.0 on 1 terminal", w)
	}
	terminals.Store(0) // a voice assistant is still on
	stillServing(t, restarted)
	live.Store(false)
	restarts(t, restarted)
}

// Restart Now, from the app or a phone's Update: asked first, then at once.
func TestReplacedHostRestartsNowWhenAgreed(t *testing.T) {
	var terminals atomic.Int32
	var live atomic.Bool
	terminals.Store(2)
	u, restarted := waitingUpdater(t, &terminals, &live)
	got, err := u.Update(context.Background(), false)
	if err != nil || got.To != "0.2.0" || got.Busy == nil || got.Busy.Terminals != 2 {
		t.Fatalf("result %+v, err %v: want busy with 2 terminals", got, err)
	}
	stillServing(t, restarted)
	if got, err = u.Update(context.Background(), true); err != nil || got.To != "0.2.0" || got.Busy != nil {
		t.Fatalf("result %+v, err %v: want a restart into 0.2.0", got, err)
	}
	restarts(t, restarted)
}

// Work a phone agreed to stop before the app downloaded anything isn't waited
// on once the app is replaced: open terminals would hold the update forever.
func TestAgreeingBeforeTheAppUpdatesSkipsTheWait(t *testing.T) {
	f := newFixture(t, "0.1.0", "0.2.0")
	f.terminals = 1
	f.u.d.Handoff = func(context.Context) error { return nil }
	if _, err := f.u.Update(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	go f.u.Replaced(t.Context(), "0.2.0")
	restarts(t, f.restarted)
}

// A voice session has no count to ask with, so an update that didn't agree to
// stop work leaves it going.
func TestUpdateWithoutNowKeepsWaitingOnAVoiceSession(t *testing.T) {
	var terminals atomic.Int32
	var live atomic.Bool
	live.Store(true)
	u, restarted := waitingUpdater(t, &terminals, &live)
	if got, err := u.Update(context.Background(), false); err != nil || got.To != "0.2.0" {
		t.Fatalf("result %+v, err %v", got, err)
	}
	stillServing(t, restarted)
	live.Store(false)
	restarts(t, restarted)
}

func TestAFailedHandoffAgreesToNothing(t *testing.T) {
	f := newFixture(t, "0.1.0", "0.2.0")
	f.terminals = 1
	f.u.d.Handoff = func(context.Context) error { return errors.New("no app") }
	if _, err := f.u.Update(context.Background(), true); err == nil {
		t.Fatal("the failed handoff said nothing")
	}
	if f.u.agreed() {
		t.Fatal("the next update may cut work off")
	}
}
