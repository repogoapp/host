// Package assistants lists, starts, stops and mutes the voice assistants on
// this Mac: apps you control the Mac by talking to, such as OpenAI's Skydive.
// None has a public control, so each driver uses whatever its app answers
// to; callers see one shape for all of them, and assistants.changed whenever
// one changes.
package assistants

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/errkind"
)

// State is what an assistant is doing.
type State string

const (
	NotInstalled State = "not_installed"
	NotRunning   State = "not_running" // installed, its app isn't open
	Unavailable  State = "unavailable" // RepoGo can't read it; Problem says why
	Closed       State = "closed"      // running, nothing on screen
	Open         State = "open"        // showing, no session
	Muted        State = "muted"       // a session is running, not hearing the mic
	Listening    State = "listening"   // a session is running and hearing the mic
)

// Active is whether a session is running.
func (s State) Active() bool { return s == Muted || s == Listening }

// Assistant is one assistant and what it's doing.
type Assistant struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	State State  `json:"state"`
	// Problem is why it's Unavailable.
	Problem string `json:"problem,omitempty"`
}

// driver is one assistant app. status reads it; start, stop and mute act and
// may wait on the app's own steps, and the service waits for the state to follow.
type driver interface {
	id() string
	name() string
	status(context.Context) (State, error)
	start(context.Context) error
	stop(context.Context) error
	mute(ctx context.Context, muted bool) error
}

var (
	ErrUnknown   = errkind.New(errkind.NotFound, "no such assistant")
	errNoSession = errkind.New(errkind.Invalid, "no session; start it first")
	errTimedOut  = errkind.New(errkind.Unavailable, "the assistant didn't respond in time")
)

const (
	// timeout bounds one change, its wait for an earlier one included.
	timeout = 10 * time.Second
	// watchEvery is how often Run looks for changes made outside RepoGo,
	// such as a session the user ended by voice.
	watchEvery = 2 * time.Second
)

// Service is every assistant RepoGo knows.
type Service struct {
	drivers []driver
	events  emit.Sink
	log     *slog.Logger

	// changing holds one change at a time: two starts at once could both see
	// a closed assistant and both start it, which a toggling driver would undo.
	changing chan struct{}

	// publishing keeps a read and its send together, so an older list is
	// never sent after a newer one.
	publishing sync.Mutex
	sent       []Assistant
}

// New returns the service, telling events of each change.
func New(events emit.Sink, log *slog.Logger) *Service {
	return &Service{drivers: []driver{skydive{}}, events: events, log: log, changing: make(chan struct{}, 1)}
}

// List reports every assistant, installed or not, in a fixed order. One
// that can't be read is listed Unavailable rather than failing the rest.
func (s *Service) List(ctx context.Context) []Assistant {
	out := make([]Assistant, 0, len(s.drivers))
	for _, d := range s.drivers {
		out = append(out, read(ctx, d))
	}
	return out
}

// Get reports one assistant.
func (s *Service) Get(ctx context.Context, id string) (Assistant, error) {
	d, err := s.find(id)
	if err != nil {
		return Assistant{}, err
	}
	return read(ctx, d), nil
}

// Start begins a session and waits until it's running. Starting a running
// session is a no-op.
func (s *Service) Start(ctx context.Context, id string) (Assistant, error) {
	return s.change(ctx, id, State.Active, nil, driver.start)
}

// Stop ends the session and waits until it has. Stopping an assistant with
// no session is a no-op.
func (s *Service) Stop(ctx context.Context, id string) (Assistant, error) {
	return s.change(ctx, id, func(st State) bool { return !st.Active() }, nil, driver.stop)
}

// Mute turns the session's mic off or back on and waits until it has.
func (s *Service) Mute(ctx context.Context, id string, muted bool) (Assistant, error) {
	want := Listening
	if muted {
		want = Muted
	}
	needsSession := func(a Assistant) error {
		if !a.State.Active() {
			return errNoSession
		}
		return nil
	}
	return s.change(ctx, id, func(st State) bool { return st == want }, needsSession,
		func(d driver, ctx context.Context) error { return d.mute(ctx, muted) })
}

// Run sends assistants.changed for changes made outside RepoGo until ctx ends.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(watchEvery)
	defer t.Stop()
	for {
		s.publish(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// change runs act unless the assistant is already done, then waits for done.
// ready, when set, refuses an assistant act can't work on.
func (s *Service) change(ctx context.Context, id string, done func(State) bool, ready func(Assistant) error,
	act func(driver, context.Context) error) (Assistant, error) {
	d, err := s.find(id)
	if err != nil {
		return Assistant{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	select {
	case s.changing <- struct{}{}:
		defer func() { <-s.changing }()
	case <-ctx.Done():
		return Assistant{}, errTimedOut
	}
	defer s.publish(context.WithoutCancel(ctx))

	a := read(ctx, d)
	switch {
	case done(a.State):
		return a, nil
	case a.State == NotInstalled:
		return a, errkind.New(errkind.Unavailable, a.Name+" isn't installed")
	case a.State == Unavailable:
		return a, errkind.New(errkind.Unavailable, a.Problem)
	}
	if ready != nil {
		if err := ready(a); err != nil {
			return a, err
		}
	}
	if err := act(d, ctx); err != nil {
		return a, timedOut(err)
	}
	err = poll(ctx, func() (bool, error) {
		st, err := d.status(ctx)
		a.State = st
		return err == nil && done(st), err
	})
	return a, timedOut(err)
}

// publish sends assistants.changed when the list differs from the last one sent.
func (s *Service) publish(ctx context.Context) {
	s.publishing.Lock()
	defer s.publishing.Unlock()
	list := s.List(ctx)
	if slices.Equal(list, s.sent) {
		return
	}
	s.sent = list
	s.events.All(Changed{Assistants: list})
}

func (s *Service) find(id string) (driver, error) {
	for _, d := range s.drivers {
		if d.id() == id {
			return d, nil
		}
	}
	return nil, ErrUnknown.Errorf("%q", id)
}

// read is an assistant as it is now; one that can't be read is Unavailable.
func read(ctx context.Context, d driver) Assistant {
	a := Assistant{ID: d.id(), Name: d.name()}
	st, err := d.status(ctx)
	if err != nil {
		a.State, a.Problem = Unavailable, err.Error()
	} else {
		a.State = st
	}
	return a
}

// timedOut says a deadline plainly, as it reaches the phone.
func timedOut(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return errTimedOut
	}
	return err
}

// poll calls ok until it's true, fails, or ctx ends: apps take a moment to
// show a change.
func poll(ctx context.Context, ok func() (bool, error)) error {
	for {
		if done, err := ok(); done || err != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
}
