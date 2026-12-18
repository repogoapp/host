package screens

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type fakeAudio struct {
	starts   []string
	updates  []string
	children []*audioChild
	reject   bool
	noAck    bool
	silent   bool
	exits    []*audioChild
	stalled  atomic.Bool
}

type fakePipe struct {
	fake  *fakeAudio
	child *audioChild
}

func (p fakePipe) Write(b []byte) (int, error) {
	p.fake.updates = append(p.fake.updates, string(b))
	if !p.fake.noAck {
		p.child.messages <- audioMessage{Updated: !p.fake.reject}
	}
	return len(b), nil
}

func (p fakePipe) Close() error {
	p.fake.exits = append(p.fake.exits, p.child)
	select {
	case <-p.child.done:
	default:
		close(p.child.done)
	}
	return nil
}

func fakeSource(t *testing.T) (*audioSource, *fakeAudio) {
	f := new(fakeAudio)
	s := newAudioSource()
	close(s.ready)
	s.probe = func() bool { return !f.stalled.Load() }
	s.start = func(args []string, _ func([]byte) error) (*audioChild, error) {
		for _, previous := range f.children {
			select {
			case <-previous.stopping:
				select {
				case <-previous.done:
				default:
					t.Error("started another child between EOF and exit")
				}
			default:
			}
		}
		c := &audioChild{stopping: make(chan struct{}), messages: make(chan audioMessage, 1), done: make(chan struct{}), kill: func() { t.Error("unexpected kill") }}
		c.input = fakePipe{f, c}
		f.children = append(f.children, c)
		f.starts = append(f.starts, args[0]+" "+args[2])
		raw := `{"audio":{"sample_rate":48000,"channels":2}}`
		if args[0] == "miccap" {
			raw = fmt.Sprintf(`{"mic":{"pid":%d}}`, len(f.children))
		}
		var msg audioMessage
		if err := json.Unmarshal([]byte(raw), &msg); err != nil {
			t.Fatal(err)
		}
		if !f.silent {
			c.messages <- msg
		}
		return c, nil
	}
	return s, f
}

func joinSound(t *testing.T, s *audioSource) *soundListener {
	t.Helper()
	l, c, err := s.join(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !c.On || *c.Codec != AudioCodecAAC || *c.SampleRate != 48000 || *c.Channels != 2 {
		t.Fatalf("configuration: %+v", c)
	}
	return l
}

func TestSoundSharesOneTapAndIsolatesSlowPhones(t *testing.T) {
	s, f := fakeSource(t)
	first := joinSound(t, s)
	second := joinSound(t, s)
	for i := range 20 {
		s.broadcast([]byte{byte(i)})
		if got := <-second.frames; got[0] != byte(i) {
			t.Fatalf("frame %v", got)
		}
	}
	if got := <-first.frames; got[0] != 0 {
		t.Fatalf("first frame %v", got)
	}
	s.leave(first)
	if len(f.starts) != 1 || s.sound == nil {
		t.Fatalf("starts %v, child %v", f.starts, s.sound)
	}
	s.leave(second)
	select {
	case <-f.children[0].done:
	default:
		t.Fatal("last leave didn't stop the child")
	}
}

func TestSoundExcludesEveryMicUntilExit(t *testing.T) {
	s, f := fakeSource(t)
	ctx := t.Context()
	first, err := s.startMic(ctx, "one", "A")
	if err != nil {
		t.Fatal(err)
	}
	l := joinSound(t, s)
	second, err := s.startMic(ctx, "two", "B")
	if err != nil {
		t.Fatal(err)
	}
	s.stopMic(ctx, first)
	s.stopMic(ctx, second)
	s.leave(l)
	if !slices.Equal(f.starts, []string{"miccap A", "audiocap [1]", "miccap B"}) || !slices.Equal(f.updates, []string{"[1,3]\n", "[3]\n", "[]\n"}) {
		t.Fatalf("starts %v, updates %q", f.starts, f.updates)
	}
}

type holdingPipe struct {
	fakePipe
	eof chan struct{}
}

func (p holdingPipe) Close() error { close(p.eof); return nil }

func TestAudioWaitsForExitBeforeStartingAnotherChild(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, f := fakeSource(t)
		first := joinSound(t, s)
		c := s.sound
		eof := make(chan struct{})
		c.input = holdingPipe{c.input.(fakePipe), eof}
		go s.leave(first)
		<-eof
		if s.mu.TryLock() {
			s.mu.Unlock()
			close(c.done)
			t.Fatal("audio lock released before the previous child exited")
		}
		go func() {
			second, _, err := s.join(t.Context())
			if err != nil {
				t.Error(err)
				return
			}
			s.leave(second)
		}()
		go func() {
			mic, err := s.startMic(t.Context(), "one", "A")
			if err != nil {
				t.Error(err)
				return
			}
			s.stopMic(t.Context(), mic)
		}()
		close(c.done)
		synctest.Wait()
		if len(f.starts) != 3 {
			t.Fatalf("starts after teardown: %v", f.starts)
		}
	})
}

func TestRejectedExclusionsWaitForExitAndRespectKillCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, f := fakeSource(t)
		l := joinSound(t, s)
		f.reject = true
		c := s.sound
		eof := make(chan struct{})
		c.input = holdingPipe{c.input.(fakePipe), eof}
		killed := make(chan struct{})
		c.kill = func() { c.signaled = true; close(killed) }
		start := time.Now()
		go func() {
			mic, err := s.startMic(t.Context(), "one", "A")
			if err != nil {
				t.Error(err)
				return
			}
			s.leave(l)
			s.stopMic(t.Context(), mic)
		}()
		<-eof
		<-killed
		synctest.Wait()
		if time.Since(start) != childWait || len(f.starts) != 2 {
			t.Fatalf("killed after %v, starts %v", time.Since(start), f.starts)
		}
		close(c.done)
		synctest.Wait()
		if len(f.starts) != 2 {
			t.Fatalf("restarted after forced kill: %v", f.starts)
		}
		if err := <-l.failed; !errors.Is(err, errAudioStalled) {
			t.Fatalf("missing cooldown: %v", err)
		}
		<-time.After(audioCooldown)
		s.leave(joinSound(t, s))
	})
}

func TestAudioStallStopsAllListenersAndRefusesNewTaps(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, f := fakeSource(t)
		a, b := joinSound(t, s), joinSound(t, s)
		f.stalled.Store(true)
		for _, l := range []*soundListener{a, b} {
			if err := <-l.failed; !errors.Is(err, errAudioStalled) {
				t.Fatal(err)
			}
		}
		if _, _, err := s.join(t.Context()); !errors.Is(err, errAudioStalled) || len(f.starts) != 1 {
			t.Fatalf("starts %v, err %v", f.starts, err)
		}
		f.stalled.Store(false)
		s.leave(joinSound(t, s))
	})
}

func TestAudioProbeBoundsStuckReads(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		blocked := make(chan struct{})
		var calls atomic.Int32
		probe := audioProbe(func() { calls.Add(1); <-blocked })
		for range 2 {
			start := time.Now()
			if probe() || time.Since(start) != audioTimeout {
				t.Fatal("probe didn't time out")
			}
		}
		if calls.Load() != 1 {
			t.Fatal("left another thread in Core Audio")
		}
		close(blocked)
		synctest.Wait()
		if !probe() {
			t.Fatal("probe didn't recover")
		}
	})
}

func TestSoundSwitchReportsOnOffAndFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := testController(Screen{Kind: KindDisplay})
		c.m.audio, _ = fakeSource(t)
		var replies []StreamAudio
		out := soundOut{c: c, reply: func(msg any) error { replies = append(replies, *msg.(StreamMessage).Audio); return nil }}
		sw := audioSwitch{run: out.run, say: out.say}
		for _, on := range []bool{true, true, false, true} {
			sw.set(t.Context(), on)
			synctest.Wait()
		}
		child := c.m.audio.sound
		child.err = errors.New("lost output")
		close(child.done)
		synctest.Wait()
		sw.stop()
		if len(replies) != 4 || !replies[0].On || replies[1].On || !replies[2].On || replies[3].Error != "lost output" {
			t.Fatalf("replies %+v", replies)
		}
	})
}

func TestMicReconnectRetiresOnlyItsOwnDevice(t *testing.T) {
	s, f := fakeSource(t)
	l := joinSound(t, s)
	ctx := t.Context()
	old, err := s.startMic(ctx, "one", "A")
	if err != nil {
		t.Fatal(err)
	}
	next, err := s.startMic(ctx, "one", "A")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-old.done:
	default:
		t.Fatal("replaced a live mic")
	}
	s.stopMic(ctx, old)
	s.stopMic(ctx, next)
	s.leave(l)
	if !slices.Equal(f.updates, []string{"[2]\n", "[3]\n", "[]\n"}) {
		t.Fatalf("updates %q", f.updates)
	}
}

func TestMicStaysExcludedThroughTeardown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, f := fakeSource(t)
		l := joinSound(t, s)
		mic, err := s.startMic(t.Context(), "one", "A")
		if err != nil {
			t.Fatal(err)
		}
		eof := make(chan struct{})
		mic.input = holdingPipe{mic.input.(fakePipe), eof}
		go s.stopMic(t.Context(), mic)
		<-eof
		synctest.Wait()
		if !slices.Equal(f.updates, []string{"[2]\n"}) {
			t.Fatalf("updates before exit %q", f.updates)
		}
		close(mic.done)
		synctest.Wait()
		if !slices.Equal(f.updates, []string{"[2]\n", "[]\n"}) {
			t.Fatalf("updates after exit %q", f.updates)
		}
		s.leave(l)
	})
}

func TestRejectedExclusionsRestartAfterCleanExit(t *testing.T) {
	s, f := fakeSource(t)
	l := joinSound(t, s)
	f.reject = true
	mic, err := s.startMic(t.Context(), "one", "A")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.starts, []string{"audiocap []", "miccap A", "audiocap [2]"}) {
		t.Fatal(f.starts)
	}
	s.leave(l)
	s.stopMic(t.Context(), mic)
}

func TestAudioStartupTimeoutAndCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, f := fakeSource(t)
		f.silent = true
		start := time.Now()
		if _, _, err := s.join(t.Context()); !errors.Is(err, errAudioStartup) || time.Since(start) != audioStartup {
			t.Fatalf("startup ended after %v: %v", time.Since(start), err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() { _, _, err := s.join(ctx); result <- err }()
		synctest.Wait()
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if len(f.starts) != 2 || !slices.Equal(f.exits, f.children) {
			t.Fatalf("didn't stop both helpers: %v", f.starts)
		}
	})
}

func TestAudioStartupKillBlocksNextMic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, f := fakeSource(t)
		f.silent = true
		start := s.start
		s.start = func(args []string, frame func([]byte) error) (*audioChild, error) {
			child, err := start(args, frame)
			child.input = holdingPipe{child.input.(fakePipe), make(chan struct{})}
			child.kill = func() { child.signaled = true; close(child.done) }
			return child, err
		}
		if _, _, err := s.join(t.Context()); !errors.Is(err, errAudioStartup) {
			t.Fatal(err)
		}
		if _, err := s.startMic(t.Context(), "one", "A"); !errors.Is(err, errAudioStalled) || len(f.starts) != 1 {
			t.Fatalf("after kill starts %v: %v", f.starts, err)
		}
	})
}

func TestAudioAckTimeoutDisablesSound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, f := fakeSource(t)
		l := joinSound(t, s)
		f.noAck = true
		start := time.Now()
		mic, err := s.startMic(t.Context(), "one", "A")
		if err != nil {
			t.Fatal(err)
		}
		if err := <-l.failed; !errors.Is(err, errAudioStalled) || time.Since(start) != audioTimeout || s.sound != nil {
			t.Fatalf("timeout after %v: %v", time.Since(start), err)
		}
		s.stopMic(t.Context(), mic)
	})
}

func TestSoundCrashNotifiesBothPhonesAndCoolsDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, f := fakeSource(t)
		a, b := joinSound(t, s), joinSound(t, s)
		crash := errors.New("helper crashed")
		s.sound.signaled = true
		s.sound.err = crash
		close(s.sound.done)
		for _, l := range []*soundListener{a, b} {
			if err := <-l.failed; err != crash {
				t.Fatal(err)
			}
		}
		if _, _, err := s.join(t.Context()); !errors.Is(err, errAudioStalled) || len(f.starts) != 1 {
			t.Fatalf("during cooldown starts %v: %v", f.starts, err)
		}
		<-time.After(audioCooldown)
		s.leave(joinSound(t, s))
	})
}

func TestDeadMicDropsOutOfExclusionsAndLeavesSoundOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, f := fakeSource(t)
		l := joinSound(t, s)
		mic, err := s.startMic(t.Context(), "one", "A")
		if err != nil {
			t.Fatal(err)
		}
		mic.signaled = true
		mic.err = errors.New("mic crashed")
		close(mic.done)
		if ids := s.exclusions(); len(ids) != 0 {
			t.Fatalf("dead PID in %v", ids)
		}
		s.stopMic(t.Context(), mic)
		if s.sound == nil || !slices.Equal(f.updates, []string{"[2]\n", "[]\n"}) {
			t.Fatalf("updates %q", f.updates)
		}
		if _, err := s.startMic(t.Context(), "two", "B"); !errors.Is(err, errAudioStalled) {
			t.Fatalf("mic cooldown: %v", err)
		}
		s.leave(l)
	})
}

func TestAudioRestoreGatesFirstStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, f := fakeSource(t)
		s.ready = make(chan struct{})
		joined := make(chan *soundListener, 1)
		go func() {
			l, _, err := s.join(t.Context())
			if err != nil {
				t.Error(err)
			}
			joined <- l
		}()
		synctest.Wait()
		if len(f.starts) != 0 {
			t.Fatalf("started before cleanup: %v", f.starts)
		}
		close(s.ready)
		s.leave(<-joined)
	})
}

func TestManagerClosesMicsBeforeSound(t *testing.T) {
	s, f := fakeSource(t)
	m := Manager{audio: s}
	l := joinSound(t, s)
	for _, id := range []string{"one", "two"} {
		if _, err := s.startMic(t.Context(), id, id); err != nil {
			t.Fatal(err)
		}
	}
	m.Close()
	m.Close()
	s.leave(l)
	if len(f.exits) != 3 || f.exits[2] != f.children[0] {
		t.Fatalf("expected both mics before sound: %v", f.exits)
	}
	if _, _, err := s.join(t.Context()); !errors.Is(err, context.Canceled) {
		t.Fatalf("joined after close: %v", err)
	}
}

func TestMicDefaultTimeoutStillBalancesClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		done, start, stop := make(chan struct{}), make(chan struct{}), make(chan struct{})
		var calls []string
		changes := micDefaults(done, func() error { <-start; calls = append(calls, "start"); return nil }, func() error { <-stop; calls = append(calls, "stop"); return nil })
		if err := changes.wait(); err != errAudioStalled {
			t.Fatal(err)
		}
		close(done)
		close(start)
		if err := changes.wait(); err != nil {
			t.Fatal(err)
		}
		if err := changes.wait(); err != errAudioStalled {
			t.Fatal(err)
		}
		close(stop)
		if err := changes.wait(); err != nil || !slices.Equal(calls, []string{"start", "stop"}) {
			t.Fatalf("calls %v: %v", calls, err)
		}
	})
}

func TestAudioCleanStartupFailureKeepsOriginalError(t *testing.T) {
	s, f := fakeSource(t)
	f.silent = true
	start := s.start
	denied := errors.New("Recording permission denied.")
	s.start = func(args []string, frame func([]byte) error) (*audioChild, error) {
		child, err := start(args, frame)
		child.err = denied
		close(child.done)
		return child, err
	}
	for range 2 {
		if _, _, err := s.join(t.Context()); err != denied {
			t.Fatalf("startup error = %v", err)
		}
	}
	s.stopChild(f.children[0])
	if len(f.exits) != 2 {
		t.Fatalf("closed %d times", len(f.exits))
	}
}

func TestHostShutdownDetachesSoundSilently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, _ := testController(Screen{Kind: KindDisplay})
		c.m.audio, _ = fakeSource(t)
		var replies []StreamAudio
		out := soundOut{c: c, reply: func(msg any) error { replies = append(replies, *msg.(StreamMessage).Audio); return nil }}
		out.control = audioSwitch{run: out.run, say: out.say}
		out.control.set(t.Context(), true)
		synctest.Wait()
		c.m.Close()
		synctest.Wait()
		out.control.set(t.Context(), true)
		synctest.Wait()
		out.control.stop()
		if len(replies) != 1 || !replies[0].On {
			t.Fatalf("unexpected shutdown replies: %+v", replies)
		}
	})
}
