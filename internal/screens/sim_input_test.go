package screens

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/screens/capture"
	"github.com/repogoapp/host/internal/testwait"
)

// fakeSimInput stands in for `simcap <udid> input`, the udid a folder: it adds
// each line it takes to "lines", and "overlap" when another is running there.
// A "stuck" file has it say touches won't play; "dies" has it exit at once;
// "hangs" has the first one never read its input.
func fakeSimInput(dir string) {
	at := func(name string) string { return filepath.Join(dir, name) }
	exists := func(name string) bool { _, err := os.Stat(at(name)); return err == nil }
	if exists("dies") {
		os.Stderr.WriteString("no simulator with that id\n")
		os.Exit(1)
	}
	lock, err := os.OpenFile(at("running"), os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		os.WriteFile(at("overlap"), nil, 0o600)
	}
	lock.Close()
	ready := `{"input":{}}`
	if exists("stuck") {
		ready = `{"input":{"error":"restart it"}}`
	}
	os.Stdout.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(ready))|hostMessage), ready...))
	if exists("hangs") {
		os.Remove(at("hangs"))
		time.Sleep(time.Minute) // never reads; killed
	}
	lines, _ := os.OpenFile(at("lines"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	io.Copy(lines, os.Stdin)
	// Leaving takes the real one a moment, which the next must wait out.
	time.Sleep(100 * time.Millisecond)
	os.Remove(at("running"))
	os.Exit(0)
}

// fakeSimulator is a simulator whose input goes to fakeSimInput, and its folder.
func fakeSimulator(t *testing.T) (*controller, string) {
	dir := t.TempDir()
	c, _ := testController(Screen{ID: dir, Kind: KindSimulator, Platform: PlatformIOS})
	t.Cleanup(func() {
		c.sim.close()
		testwait.For(t, "the input process to go", func() bool { return !c.sim.up() })
		if _, err := os.Stat(filepath.Join(dir, "overlap")); err == nil {
			t.Error("two input processes ran at once")
		}
	})
	return c, dir
}

func (s *simInput) up() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.run != nil
}

// played is every input the simulator took.
func played(t *testing.T, dir string) []capture.Input {
	b, err := os.ReadFile(filepath.Join(dir, "lines"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	var out []capture.Input
	for _, line := range bytes.Split(b, []byte("\n")) {
		var in capture.Input
		if json.Unmarshal(line, &in) == nil {
			out = append(out, in)
		}
	}
	return out
}

func touchInput(phase TouchPhase) capture.Input {
	return capture.Input{Touch: string(phase), X: 0.25, Y: 0.75}
}

// Views and agents at once, coming and going, share one input process.
func TestASimulatorHasOneInputProcess(t *testing.T) {
	c, dir := fakeSimulator(t)
	var all sync.WaitGroup
	for range 6 {
		all.Go(func() {
			defer c.sim.hold(t.Context())()
			if err := c.sim.send(t.Context(), touchInput(TouchUp)); err != nil {
				t.Error(err)
			}
		})
	}
	all.Wait()
	testwait.For(t, "every touch", func() bool { return len(played(t, dir)) == 6 })
}

// One stopped for being idle is gone before the next starts, which the next
// input does; one with a view open stays however long it's idle.
func TestSimulatorInputStopsWhenIdleAndStartsAgain(t *testing.T) {
	c, dir := fakeSimulator(t)
	idle := func() {
		c.sim.mu.Lock()
		c.sim.used = time.Now().Add(-inputIdle)
		c.sim.mu.Unlock()
		c.sim.stopIdle()
	}
	release := c.sim.hold(t.Context())
	first, err := c.sim.running(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	idle()
	if now, _ := c.sim.running(t.Context()); now != first {
		t.Fatal("stopped with a view open")
	}
	release()
	idle()
	if err := c.sim.send(t.Context(), touchInput(TouchUp)); err != nil {
		t.Fatal(err)
	}
	if now, _ := c.sim.running(t.Context()); now == first {
		t.Fatal("still the first process after it was idle")
	}
	testwait.For(t, "the touch", func() bool { return len(played(t, dir)) == 1 })
}

// A simulator that stopped answering says so for touches and keys, and still
// takes the rest.
func TestAStuckSimulatorSaysSo(t *testing.T) {
	c, dir := fakeSimulator(t)
	if err := os.WriteFile(filepath.Join(dir, "stuck"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, in := range []capture.Input{touchInput(TouchDown), {Key: &capture.Key{Keysym: 'a'}}, {Action: capture.ActionText, Value: "a"}} {
		if err := c.sim.send(t.Context(), in); err == nil || err.Error() != "restart it" {
			t.Fatalf("send %+v = %v", in, err)
		}
	}
	if err := c.sim.send(t.Context(), capture.Input{Action: capture.ActionMemoryWarning}); err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "the action", func() bool { return len(played(t, dir)) == 1 })
}

// One that fails says why, isn't started again for each input, and is a
// moment later.
func TestSimulatorInputStartsAgainAfterItFails(t *testing.T) {
	c, dir := fakeSimulator(t)
	dies := filepath.Join(dir, "dies")
	if err := os.WriteFile(dies, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := c.sim.send(t.Context(), touchInput(TouchUp)); err == nil || !strings.Contains(err.Error(), "no simulator") {
			t.Fatalf("send = %v", err)
		}
		os.Remove(dies) // the second is refused without a start
	}
	c.sim.mu.Lock()
	c.sim.failedAt = time.Now().Add(-inputRetry)
	c.sim.mu.Unlock()
	if err := c.sim.send(t.Context(), touchInput(TouchUp)); err != nil {
		t.Fatal(err)
	}
}

// A view on a simulator captures only: its touches go to the input process,
// what its frames need to its own child. One that ends lifts its finger, as
// the process outlives it.
func TestASimulatorViewSplitsItsInput(t *testing.T) {
	c, dir := fakeSimulator(t)
	defer c.sim.hold(t.Context())()
	view := filepath.Join(t.TempDir(), "view")
	q := newInputQueue()
	q.push(item{device: capture.Input{Action: capture.ActionKeyframe}})
	q.push(item{device: touchInput(TouchDown)})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- streamChild(ctx, c, func([]byte) error { return nil }, nil, q, []string{"test-child", view}, nil)
	}()
	testwait.For(t, "the touch", func() bool { return len(played(t, dir)) == 1 })
	cancel()
	ended := time.Now()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if took := time.Since(ended); took > childWait/2 {
		t.Errorf("the view took %v to close, as if its child was killed", took)
	}
	testwait.For(t, "the finger to lift", func() bool { return len(played(t, dir)) == 2 })
	if in := played(t, dir)[1]; in != touchInput(TouchCancel) {
		t.Errorf("ended with %+v, want the finger lifted where it was", in)
	}
	if b, _ := os.ReadFile(view); strings.TrimSpace(string(b)) != `{"action":"keyframe"}` {
		t.Errorf("the view's child took %s, want only the keyframe", b)
	}
}

// A process that stops reading its input is stopped, so a view never waits on
// it for good, and the next one plays.
func TestHungSimulatorInputIsReplaced(t *testing.T) {
	wait := inputStall
	inputStall = 100 * time.Millisecond
	t.Cleanup(func() { inputStall = wait })
	c, dir := fakeSimulator(t)
	os.WriteFile(filepath.Join(dir, "hangs"), nil, 0o600)
	big := capture.Input{Action: capture.ActionText, Value: strings.Repeat("a", 1<<20)} // past the pipe's buffer
	failed := make(chan error, 1)
	go func() { failed <- c.sim.send(t.Context(), big) }()
	select {
	case err := <-failed:
		if err == nil {
			t.Fatal("a hung process took the input")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting on a hung process")
	}
	os.Remove(filepath.Join(dir, "running")) // killed, it couldn't
	if err := c.sim.send(t.Context(), touchInput(TouchUp)); err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "the next one to play", func() bool { return len(played(t, dir)) == 1 })
}

// A simulator started again gets a new controller, whose input waits for the
// old one's to go.
func TestANewControllersInputWaitsForTheOlds(t *testing.T) {
	old, dir := fakeSimulator(t)
	if _, err := old.sim.running(t.Context()); err != nil {
		t.Fatal(err)
	}
	c, _ := testController(Screen{ID: dir, Kind: KindSimulator, Platform: PlatformIOS})
	c.sim.prev = old.sim
	t.Cleanup(func() {
		c.sim.close()
		testwait.For(t, "the new input to go", func() bool { return !c.sim.up() })
	})
	if err := c.sim.send(t.Context(), touchInput(TouchUp)); err != nil {
		t.Fatal(err)
	}
	if old.sim.up() {
		t.Fatal("the old input still runs")
	}
}
