package screens

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/screens/capture"
)

// simInput plays every view's and agent's input on a simulator through one
// `simcap input` process, never two at once: each registers touch and
// keyboard services inside the simulator, and one arriving as another leaves
// can deadlock the simulator's event server, which then takes no touch until
// the simulator restarts.
type simInput struct {
	c *controller

	mu sync.Mutex
	// run is the process now, until it has exited; nil for none.
	run *inputRun
	// views keep it running, and used and idle for inputIdle after the rest.
	views int
	used  time.Time
	idle  *time.Timer
	// failed is why the last one ended by itself, at failedAt.
	failed   error
	failedAt time.Time
	closed   bool
	// prev is the input of this simulator's last run, until it's gone.
	prev *simInput
}

// inputRun is one `simcap input` process.
type inputRun struct {
	*child
	stop context.CancelFunc
	// ending is set once it was told to stop; simInput.mu.
	ending bool
	// ready closes once it plays input: stuck is why it can't play touches
	// and keys, set before.
	ready chan struct{}
	stuck error
	// said is its first word on that; the channel closes only once.
	said sync.Once
	// gone closes once it has exited.
	gone chan struct{}
}

const (
	// inputIdle is how long the process stays with no view open and no input.
	inputIdle = 2 * time.Minute
	// inputRetry is how long after one failed the next is started, so a
	// finger's moves don't each start one.
	inputRetry = 3 * time.Second
)

// inputStall is how long a write to the process may take before it's hung.
var inputStall = 5 * time.Second

// hold keeps the input ready while a view is open, starting it now so the
// first touch doesn't wait for it.
func (s *simInput) hold(ctx context.Context) (release func()) {
	s.mu.Lock()
	s.views++
	s.mu.Unlock()
	go s.running(ctx)
	return func() {
		s.mu.Lock()
		s.views--
		s.usedLocked()
		s.mu.Unlock()
	}
}

// send plays one input, waiting for the process to be ready.
func (s *simInput) send(ctx context.Context, in capture.Input) error {
	run, err := s.running(ctx)
	if err != nil {
		return err
	}
	if run.stuck != nil && touchesOrTypes(in) {
		return run.stuck
	}
	return s.write(run, in)
}

// write sends the process one input. One that has stopped reading is hung:
// it's stopped, which fails the writes waiting on it, and the next input
// starts another.
func (s *simInput) write(run *inputRun, in capture.Input) error {
	hung := time.AfterFunc(inputStall, func() {
		fmt.Fprintln(os.Stderr, "screens: simulator input stopped answering; starting it again")
		s.mu.Lock()
		defer s.mu.Unlock()
		run.endLocked()
	})
	defer hung.Stop()
	return run.send(in)
}

// touchesOrTypes is whether in goes through the simulator's touch and
// keyboard services.
func touchesOrTypes(in capture.Input) bool {
	return in.Touch != "" || in.Key != nil || in.Action == capture.ActionText || in.Action == capture.ActionPasteKeys
}

// turn has touches map through the turn the frames are shown at. One not
// running needs none: it's told as it starts.
func (s *simInput) turn(in capture.Input) {
	s.mu.Lock()
	run := s.run
	s.mu.Unlock()
	if run != nil {
		_ = s.write(run, in)
	}
}

// running is the process once it plays input, started if there's none.
func (s *simInput) running(ctx context.Context) (*inputRun, error) {
	for {
		run, err := s.current()
		if err != nil {
			return nil, err
		}
		// Ready first: a view that ended still gets to lift its finger.
		select {
		case <-run.ready:
			return run, nil
		default:
		}
		select {
		case <-run.ready:
			return run, nil
		case <-run.gone:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// current is the process now, or a new one. One on its way out is returned
// with its ready never closing, so the caller waits for it to go.
func (s *simInput) current() (*inputRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, ErrNotRunning
	}
	s.usedLocked()
	if s.prev != nil {
		if gone := s.prev.close(); gone != nil {
			return &inputRun{gone: gone}, nil
		}
		s.prev = nil
	}
	if s.run != nil {
		if s.run.ending {
			return &inputRun{gone: s.run.gone}, nil
		}
		return s.run, nil
	}
	if s.failed != nil && time.Since(s.failedAt) < inputRetry {
		return nil, s.failed
	}
	return s.startLocked()
}

// startLocked starts the process; s.mu held and s.run nil.
func (s *simInput) startLocked() (*inputRun, error) {
	args := []string{"simcap", s.c.d.ID, "input"}
	if s.c.universalHID() {
		args = append(args, "universal")
	}
	ctx, stop := context.WithCancel(context.Background())
	child, err := startChild(ctx, args)
	if err != nil {
		stop()
		return nil, err
	}
	s.run = &inputRun{child: child, stop: stop, ready: make(chan struct{}), gone: make(chan struct{})}
	go s.follow(s.run)
	return s.run, nil
}

// follow takes what the process says until it exits.
func (s *simInput) follow(run *inputRun) {
	if turn, ok := s.c.madeTurn(); ok {
		_ = run.send(turn)
	}
	err := readFrames(run.out, func([]byte) error { return nil }, s.c.fromSimcap)
	s.mu.Lock()
	asked := run.ending
	run.ending = true
	s.mu.Unlock()
	run.stop()
	run.stdin.Close()
	why := run.finish()
	if err == nil {
		err = why
	}
	if err == nil {
		err = errors.New("the simulator's input stopped")
	}
	s.mu.Lock()
	s.run = nil
	s.failed = nil
	if !asked {
		s.failed, s.failedAt = err, time.Now()
	}
	s.mu.Unlock()
	close(run.gone)
	if !asked {
		fmt.Fprintln(os.Stderr, "screens: simulator input:", err)
	}
}

// ready is the process saying it plays input, or all but touches and keys.
func (s *simInput) ready(problem string) {
	s.mu.Lock()
	run := s.run
	s.mu.Unlock()
	if run == nil {
		return
	}
	run.said.Do(func() {
		if problem != "" {
			run.stuck = errors.New(problem)
			fmt.Fprintln(os.Stderr, "screens: simulator input:", problem)
		}
		close(run.ready)
	})
}

// usedLocked keeps the process for another inputIdle; s.mu held.
func (s *simInput) usedLocked() {
	s.used = time.Now()
	if s.idle == nil {
		s.idle = time.AfterFunc(inputIdle, s.stopIdle)
		return
	}
	s.idle.Reset(inputIdle)
}

func (s *simInput) stopIdle() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.views == 0 && time.Since(s.used) >= inputIdle {
		s.stopLocked()
	}
}

func (s *simInput) stopLocked() {
	if s.run != nil {
		s.run.endLocked()
	}
}

// endLocked tells the process to stop; simInput.mu held.
func (r *inputRun) endLocked() {
	if !r.ending {
		r.ending = true
		r.stop()
		r.stdin.Close()
	}
}

// close ends the input for good, the simulator having shut down or started
// again. It answers what closes once the process is gone, nil when it is.
func (s *simInput) close() (gone chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	if s.idle != nil {
		s.idle.Stop()
	}
	s.stopLocked()
	if s.run == nil {
		return nil
	}
	return s.run.gone
}
