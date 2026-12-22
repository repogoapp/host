package permissions

import (
	"context"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/testwait"
)

func fastWatch(t *testing.T) {
	t.Helper()
	// Restart records and ask markers go here, not in the real ~/.repogo.
	t.Setenv(apphome.EnvVar, t.TempDir())
	every := watchEvery
	watchEvery = 5 * time.Millisecond
	t.Cleanup(func() { watchEvery = every })
}

func TestNewlyGrantedIsWhatAFreshProcessHasAndThisOneDoesnt(t *testing.T) {
	if _, ok := newlyGranted(Granted{IDAppControl: true}, Granted{IDAppControl: true}); ok {
		t.Fatal("a grant this process already has needs no restart")
	}
	if id, ok := newlyGranted(Granted{}, Granted{IDAppControl: true}); !ok || id != IDAppControl {
		t.Fatalf("got %q %v", id, ok)
	}
}

func TestWatchRestartsOnceAGrantArrives(t *testing.T) {
	fastWatch(t)
	current = func([]string) Granted { return Granted{} }
	t.Cleanup(func() { current = heldFirst })
	var probes atomic.Int32
	restarted := make(chan struct{})
	s := &Service{
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Probe: func(context.Context, []string) (Granted, error) {
			if probes.Add(1) < 3 {
				return Granted{}, nil
			}
			// Granted now, as only a fresh process sees.
			return Granted{IDAppControl: true}, nil
		},
		Restart: func(_ context.Context, before func()) { before(); close(restarted) },
	}
	s.Enable()
	defer s.Close()
	s.Watch()
	s.Watch() // one watcher at a time
	select {
	case <-restarted:
	case <-time.After(2 * time.Second):
		t.Fatal("no restart after the grant")
	}
	if probes.Load() < 3 {
		t.Fatal("restarted before the grant")
	}
}

func TestWatchDoesNothingWithoutARestart(t *testing.T) {
	s := &Service{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	s.Enable()
	defer s.Close()
	s.Watch()
	if s.watching {
		t.Fatal("watching with no way to restart")
	}
	if restartsItself.Load() {
		t.Fatal("steps would promise a restart that never comes")
	}
}

func TestAskRefusesAnUnknownPermission(t *testing.T) {
	s := &Service{Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if err := s.Ask(t.Context(), "camera", false); err == nil {
		t.Fatal("asked for an unknown permission")
	}
}

func TestASecondRestartForTheSamePermissionIsNotMade(t *testing.T) {
	fastWatch(t)
	current = func([]string) Granted { return Granted{} }
	t.Cleanup(func() { current = heldFirst })
	noteRestart(IDAppControl)
	restarted := make(chan struct{}, 1)
	s := &Service{
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Probe:   func(context.Context, []string) (Granted, error) { return Granted{IDAppControl: true}, nil },
		Restart: func(context.Context, func()) { restarted <- struct{}{} },
	}
	s.Enable()
	defer s.Close()
	s.Watch()
	// The watcher gives up once it sees the grant it already restarted for.
	testwait.For(t, "the watcher to stop", func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return !s.watching
	})
	select {
	case <-restarted:
		t.Fatal("restarted again for a grant the last restart didn't pick up")
	default:
	}
}
