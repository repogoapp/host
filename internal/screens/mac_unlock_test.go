package screens

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/repogoapp/host/internal/errkind"
)

func TestUnlockMac(t *testing.T) {
	for _, tc := range []struct {
		name, want                 string
		wakes, shifts, submissions int
	}{
		{"already", "already_unlocked", 0, 0, 0},
		{"ready", "unlocked", 1, 0, 1},
		{"clock", "unlocked", 1, 1, 1},
		{"wrong", "wrong_password", 1, 0, 1},
		{"slow", "unlocked", 1, 0, 1},
		{"not ready", "not_ready", 1, 1, 0},
		{"unlocked elsewhere", "unlocked", 1, 0, 0},
		{"lost focus", "not_ready", 1, 0, 1},
		{"timeout", "timed_out", 1, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				var wakes, shifts, submissions, releases int
				got, err := new(Manager).unlockMac(t.Context(), nil, loginActions{
					locked: func() bool {
						switch tc.name {
						case "already":
							return false
						case "unlocked elsewhere":
							return time.Since(start) < 300*time.Millisecond
						case "ready", "clock":
							return submissions == 0
						case "slow":
							return time.Since(start) < 5*time.Second
						default:
							return true
						}
					},
					wake: func() func() { wakes++; return func() { releases++ } },
					ready: func() bool {
						switch tc.name {
						case "clock":
							return shifts > 0
						case "not ready":
							return false
						case "wrong":
							// A brief return to the field doesn't count toward a later one.
							elapsed := time.Since(start)
							return submissions == 0 || (elapsed >= time.Second && elapsed < 1500*time.Millisecond) || elapsed >= 2*time.Second
						case "timeout":
							return submissions == 0
						default:
							return true
						}
					},
					shift:  func() error { shifts++; return nil },
					submit: func() (bool, error) { submissions++; return tc.name != "lost focus", nil },
				})
				if elapsed := time.Since(start); tc.name == "wrong" && (elapsed < 3*time.Second || elapsed > 3200*time.Millisecond) {
					t.Fatalf("expected rejection one second after focus returned, got %v", elapsed)
				}
				if err != nil || got != tc.want || wakes != tc.wakes || releases != wakes || shifts != tc.shifts || submissions != tc.submissions {
					t.Fatalf("got %q (%v), wakes %d releases %d shifts %d submissions %d", got, err, wakes, releases, shifts, submissions)
				}
			})
		})
	}
}

func TestDesktopUnlockNeedsCallersLiveMacAndSingleFlight(t *testing.T) {
	c, _ := testController(Screen{ID: DisplayID, Kind: KindDisplay, Platform: PlatformMacOS})
	m := c.m
	m.controllers[DisplayID] = c
	call := func(phone, id, password string) error {
		_, err := m.DesktopUnlock(t.Context(), phone, id, password)
		return err
	}
	if err := call("one", DisplayID, "x"); !errors.Is(err, ErrNotStreaming) {
		t.Fatal(err)
	}
	defer c.openView(&liveView{phone: "one"})()
	if err := call("two", DisplayID, "x"); !errors.Is(err, ErrNotStreaming) {
		t.Fatal(err)
	}
	if err := call("one", "sim", "x"); errkind.Of(err) != errkind.Invalid {
		t.Fatal(err)
	}
	for _, pw := range []string{"", "x\ny", "x\ty"} {
		if err := call("one", DisplayID, pw); errkind.Of(err) != errkind.Invalid {
			t.Fatal(err)
		}
	}
	started, finish := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := m.unlockMac(t.Context(), nil, loginActions{
			locked: func() bool { close(started); <-finish; return false },
		})
		done <- err
	}()
	<-started
	err := call("one", DisplayID, "x")
	close(finish)
	if first := <-done; first != nil || !errors.Is(err, errUnlockBusy) {
		t.Fatalf("first: %v, simultaneous: %v", first, err)
	}
}

func TestUnlockStopsWithView(t *testing.T) {
	closed := make(chan struct{})
	close(closed)
	_, err := new(Manager).unlockMac(t.Context(), closed, loginActions{
		locked: func() bool { return true }, ready: func() bool { return true }, wake: func() func() { return func() {} },
	})
	if !errors.Is(err, ErrNotStreaming) {
		t.Fatal(err)
	}
}
