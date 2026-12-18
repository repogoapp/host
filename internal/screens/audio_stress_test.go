//go:build darwin && cgo && audiostress

package screens

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/screens/capture"
)

var stressSignals = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP}

// A tagged test binary doubles as its own capture helpers. These run
// before the test harness so stdout carries only framed audio and JSON.
func init() {
	if len(os.Args) < 4 || (os.Args[1] != "audiocap" && os.Args[1] != "miccap") {
		return
	}
	// The parent closes stdin in order, even when the whole terminal
	// process group receives a signal.
	signal.Ignore(stressSignals...)
	var err error
	if os.Args[1] == "audiocap" {
		if os.Args[2] == "check" {
			capture.RequireAudioSignal()
		}
		err = capture.RunAudio(os.Stdin, os.Stdout, true, os.Args[3])
	} else {
		feed := capture.RepoGoMicFeedUID
		if len(os.Args) == 5 && os.Args[4] == "tap" {
			feed = ""
		}
		err = capture.RunMic(os.Stdin, os.Stdout, os.Args[2], os.Args[3], feed)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

var (
	stressTap    = flag.Bool("audio-force-tap", false, "use a mic tap even with the RepoGo Mic feed installed")
	stressTime   = flag.Duration("audio-duration", time.Minute, "time to churn real Core Audio taps")
	stressPhones = flag.Int("audio-listeners", 4, "number of simulated phones")
)

// Opt in only on a test Mac with no other capture running. This mutes
// the speakers and exercises the real mic helper with silence.
func TestAudioStress(t *testing.T) {
	if *stressPhones < 1 || *stressTime <= 0 {
		t.Fatal("duration and listener count must be positive")
	}
	checkStressHost(t)
	t.Cleanup(func() {
		if t.Failed() {
			t.Log("If Mac audio is frozen, recover in Terminal with sudo killall -9 coreaudiod.")
		}
	})
	s := newAudioSource()
	close(s.ready)
	interrupt, stop := signal.NotifyContext(t.Context(), stressSignals...)
	defer stop()
	ctx, fail := context.WithCancelCause(interrupt)
	defer fail(nil)
	manager := Manager{audio: s}
	defer manager.Close()
	started := time.Now()
	var taps, joins, probes atomic.Int64
	var mics stressMics
	s.start = func(args []string, frame func([]byte) error) (*audioChild, error) {
		if args[0] == "audiocap" {
			if taps.Add(1) == 1 {
				args[1] = "check"
			}
		} else if *stressTap {
			args = append(args, "tap")
		}
		child, err := startAudioChild(args, frame)
		if err != nil {
			return nil, err
		}
		kill := child.kill
		child.kill = func() {
			err := fmt.Errorf("%s did not exit within %v of EOF", args[0], childWait)
			t.Error(err)
			fail(err)
			kill()
		}
		return child, nil
	}
	timer := time.AfterFunc(*stressTime, func() { fail(context.DeadlineExceeded) })
	defer timer.Stop()
	var wg sync.WaitGroup
	wg.Go(func() { stressProbe(ctx, s, fail, &probes) })
	// Force one complete teardown even if random listeners keep the
	// source continuously live for the rest of the run.
	if err := verifyStressAudio(ctx, s); err != nil {
		fail(err)
	} else {
		t.Log("Verified non-silent system audio.")
	}
	wg.Go(func() { stressMic(ctx, s, fail, &mics) })
	for i := range *stressPhones {
		wg.Go(func() {
			if err := stressPhone(ctx, s, &joins); err != nil {
				fail(fmt.Errorf("phone %d: %w", i+1, err))
			}
		})
	}
	wg.Wait()
	t.Logf("%v: %d listener joins, %d sound tap starts, %d mic taps, %d feed starts, %d output probes",
		time.Since(started).Round(time.Millisecond), joins.Load(), taps.Load(), mics.taps, mics.feeds, probes.Load())
	if mics.feeds > 0 {
		t.Log("RepoGo Mic feed starts create no mic tap. Use -audio-force-tap to exercise tap against tap.")
	}
	if interrupt.Err() != nil {
		t.Fatal("Interrupted. Audio helpers stopped.")
	}
	if err := context.Cause(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	if !s.probe() {
		t.Fatal("Core Audio stopped answering during final teardown")
	}
	if taps.Load() < 2 || joins.Load() == 0 || mics.taps+mics.feeds == 0 || probes.Load() == 0 {
		t.Fatal("run too short to exercise repeated sound starts, mic changes and output probes")
	}
	if *stressTap && mics.feeds != 0 {
		t.Fatal("forced tap mode used the mic feed")
	}
}

// macOS can deliver silent buffers on denial. Play a short system sound
// while the first helper is muted so a quiet desktop is testable too.
func verifyStressAudio(ctx context.Context, s *audioSource) error {
	first, _, err := s.join(ctx)
	if err != nil {
		return fmt.Errorf("system audio startup failed: %w", err)
	}
	defer s.leave(first)
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := exec.CommandContext(check, "/usr/bin/afplay", "/System/Library/Sounds/Glass.aiff").Run(); err != nil {
		return fmt.Errorf("couldn't play the system audio check: %w", err)
	}
	select {
	case <-first.frames:
		return nil
	case err := <-first.failed:
		return err
	case <-check.Done():
		return errors.New("No non-silent system audio captured. Check System Audio Recording permission and the output device.")
	}
}

func stressDelay() <-chan time.Time {
	return time.After(time.Duration(100+rand.IntN(401)) * time.Millisecond)
}

func stressPhone(ctx context.Context, s *audioSource, joins *atomic.Int64) error {
	var active *soundListener
	defer func() {
		if active != nil {
			s.leave(active)
		}
	}()
	for ctx.Err() == nil {
		next, _, err := s.join(ctx)
		if err != nil {
			return err
		}
		joins.Add(1)
		if active != nil {
			s.leave(active)
		}
		active = next
		delay := stressDelay()
	listening:
		for {
			select {
			case <-ctx.Done():
				return nil
			case err := <-active.failed:
				return err
			case <-active.frames:
			case <-delay:
				break listening
			}
		}
		if rand.IntN(2) == 0 {
			continue // reconnect before the old stream leaves
		}
		s.leave(active)
		active = nil
		select {
		case <-ctx.Done():
			return nil
		case <-stressDelay():
		}
	}
	return nil
}

func stressProbe(ctx context.Context, s *audioSource, fail context.CancelCauseFunc, probes *atomic.Int64) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !s.probe() {
				fail(fmt.Errorf("Core Audio output probe timed out after %v", audioTimeout))
				return
			}
			probes.Add(1)
		}
	}
}

type stressMics struct{ taps, feeds int }

func stressMic(ctx context.Context, s *audioSource, fail context.CancelCauseFunc, mics *stressMics) {
	uid, name := micDevice(Phone{ID: "audiostress", Name: "Audio Stress"})
	for ctx.Err() == nil {
		mic, err := s.startMic(ctx, uid, name)
		if err != nil {
			fail(fmt.Errorf("mic startup: %w", err))
			return
		}
		if mic.feed {
			mics.feeds++
		} else {
			mics.taps++
		}
		select {
		case <-stressDelay():
		case <-ctx.Done():
		case <-mic.done:
			fail(fmt.Errorf("mic exited early: %v", mic.err))
		}
		s.stopMic(ctx, mic)
		select {
		case <-ctx.Done():
			return
		case <-stressDelay():
		}
	}
}

func checkStressHost(t *testing.T) {
	t.Helper()
	// Include executable paths with spaces, including the signed host app.
	out, err := exec.Command("/usr/bin/pgrep", "-f", `(^|/)[^/[:space:]]+ (audiocap|miccap)( |$)`).CombinedOutput()
	if err == nil {
		t.Skipf("audio helpers already running (PIDs %s)", strings.TrimSpace(string(out)))
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("checking for existing helpers: %v: %s", err, out)
	}
	// Leave time for a pending startup, an update, both waits and a last probe.
	if end, ok := t.Deadline(); ok && time.Until(end) < *stressTime+30*time.Second {
		t.Fatal("set -test.timeout at least 30 seconds longer than -audio-duration")
	}
}
