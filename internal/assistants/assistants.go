// Package assistants lists, starts and stops the voice assistants on
// this Mac: apps you control the Mac by talking to, such as OpenAI's Skydive.
// None has a public control, so each driver uses whatever its app answers
// to; callers see one shape for all of them, and assistants.changed whenever
// one changes.
package assistants

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/permissions"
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
	ID      string `json:"id"`
	Name    string `json:"name"`
	State   State  `json:"state"`
	Company string `json:"company,omitempty"`
	// Problem is why it's Unavailable.
	Problem string `json:"problem,omitempty"`
	// During a session, each kept until the next: Action is what the
	// assistant is doing, its latest step's title; Message the latest thing
	// it said; Heard the user's latest words, where it shows them.
	Action  string `json:"action,omitempty"`
	Message string `json:"message,omitempty"`
	Heard   string `json:"heard,omitempty"`
}

// lines are what an assistant shows during a session; "" for none.
type lines struct {
	action, message, heard string
}

// driver is one assistant app. status reads it, and lines what it shows
// during a session; start, listen and stop act and may wait on the app's own
// steps, and the service waits for the state to follow. listen turns a running
// session's hearing on or off.
type driver interface {
	id() string
	name() string
	company() string
	status(context.Context) (State, error)
	lines(context.Context) lines
	start(context.Context) error
	listen(ctx context.Context, on bool) error
	// leave is for a session whose device has gone: its voice goes off, however
	// it was muted, and it ends if nothing's under way. The app stays open.
	leave(context.Context) error
	stop(context.Context) error
}

// asker is a driver that needs control of other apps: which, and whether
// the host lacks it.
type asker interface {
	needsAccess() bool
	controls() []string
}

// Permissions asks macOS for a permission once ever, watching for the
// grant (permissions.Service.AskOnce).
type Permissions interface {
	AskOnce(context.Context, permissions.ID)
}

var (
	ErrUnknown   = errkind.New(errkind.NotFound, "no such assistant")
	errNoSession = errkind.New(errkind.Unavailable, "the assistant has no session running")
	// errNotPaused is a Continue asked for when no usage pause shows.
	errNotPaused = errkind.New(errkind.Unavailable, "the assistant isn't paused")
	errTimedOut  = errkind.New(errkind.Unavailable, "the assistant didn't respond in time")
)

const (
	// timeout bounds one change, its wait for an earlier one included;
	// startTimeout a start, which may first launch the app.
	timeout      = 10 * time.Second
	startTimeout = 30 * time.Second
	// watchEvery is how often Run looks for changes made outside RepoGo,
	// such as a session the user ended by voice; watchLive during a session,
	// so the assistant's lines reach the phone as it says them.
	watchEvery = 2 * time.Second
	watchLive  = 500 * time.Millisecond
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

	// last keeps each assistant's lines through its session: they fade from
	// its screen, but they're still what it last did and said.
	lastMu sync.Mutex
	last   map[string]lines
	// paused is each session Listen turned the hearing of off: an idle
	// Skydive then shows only its open pill, which is still the session.
	paused map[string]bool

	// owned is which device started each session (owner.go).
	owned ownership
	// usage is the sessions held at a usage limit (usage.go).
	usage usagePauses

	// Permissions asks for what the assistants need; nil asks nothing.
	Permissions Permissions
}

// New returns the service, telling events of each change.
func New(events emit.Sink, log *slog.Logger) *Service {
	return &Service{drivers: []driver{skydive{}}, events: events, log: log, changing: make(chan struct{}, 1),
		owned: ownership{grace: ownerGrace, by: map[string]owner{}, pending: map[string]*time.Timer{}}}
}

// List reports every assistant, installed or not, in a fixed order. One
// that can't be read is listed Unavailable rather than failing the rest.
func (s *Service) List(ctx context.Context) []Assistant {
	out := make([]Assistant, 0, len(s.drivers))
	for _, d := range s.drivers {
		out = append(out, s.read(ctx, d))
	}
	return out
}

// Get reports one assistant.
func (s *Service) Get(ctx context.Context, id string) (Assistant, error) {
	d, err := s.find(id)
	if err != nil {
		return Assistant{}, err
	}
	return s.read(ctx, d), nil
}

// Start begins a session and waits until it's running; a running one isn't
// started again. device is the one asking, "" for none: it owns the session
// either way, as a start can come again during a reconnect (owner.go).
func (s *Service) Start(ctx context.Context, id, device string) (Assistant, error) {
	a, err := s.change(ctx, id, startTimeout, State.Active, driver.start)
	// Paused until it listens: before that its open pill would read as over.
	if a.State == Listening {
		s.pause(id, false)
	}
	if err == nil {
		s.own(id, device)
	}
	return a, err
}

// Listen turns a running session's hearing on or off and waits until it has:
// off, the session goes on with what it was asked, Muted until it's turned
// on again or closed. It never starts one: off without a session is a no-op.
func (s *Service) Listen(ctx context.Context, id string, on bool) (Assistant, error) {
	a, err := s.change(ctx, id, timeout, func(st State) bool { return (st == Listening) == on },
		func(d driver, ctx context.Context) error {
			if !s.read(ctx, d).State.Active() {
				return errNoSession
			}
			// Before the press, so no read in between sees the session end.
			if !on {
				s.pause(id, true)
			}
			return d.listen(ctx, on)
		})
	// Still listening, it isn't paused; one that failed to resume still is.
	if a.State == Listening {
		s.pause(id, false)
	}
	return a, err
}

// pause records whether Listen has the session's hearing off.
func (s *Service) pause(id string, on bool) {
	s.lastMu.Lock()
	defer s.lastMu.Unlock()
	if !on {
		delete(s.paused, id)
		return
	}
	if s.paused == nil {
		s.paused = map[string]bool{}
	}
	s.paused[id] = true
}

// held is st with a paused session's open pill read as Muted; closing the
// pill ends the pause.
func (s *Service) held(id string, st State) State {
	s.lastMu.Lock()
	defer s.lastMu.Unlock()
	switch {
	case st == Open && s.paused[id]:
		return Muted
	case st == Closed || st == NotRunning:
		delete(s.paused, id)
	}
	return st
}

// Stop ends the session, closes the assistant and waits until it has.
// Stopping a closed one is a no-op. leaving is the device asking as it
// leaves the Mac, "" otherwise: the assistant then stays open (owner.go).
func (s *Service) Stop(ctx context.Context, id, leaving string) (Assistant, error) {
	if leaving != "" {
		return s.leave(ctx, id, leaving)
	}
	return s.stop(ctx, id)
}

func (s *Service) stop(ctx context.Context, id string) (Assistant, error) {
	// Open with its voice off still counts as running: stopped is closed.
	stopped := func(st State) bool { return st == Closed || st == NotRunning }
	a, err := s.change(ctx, id, timeout, stopped, driver.stop)
	if err == nil {
		s.finish(id)
	}
	return a, err
}

// Run sends assistants.changed for changes made outside RepoGo until ctx ends.
func (s *Service) Run(ctx context.Context) {
	s.leavesWith(ctx)
	s.usage.mu.Lock()
	s.usage.ctx = ctx
	s.usage.mu.Unlock()
	for {
		wait := watchEvery
		if slices.ContainsFunc(s.publish(ctx), func(a Assistant) bool { return a.State.Active() }) {
			wait = watchLive
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// change runs act unless the assistant is already done, then waits for done.
func (s *Service) change(ctx context.Context, id string, limit time.Duration, done func(State) bool,
	act func(driver, context.Context) error) (a Assistant, err error) {
	d, err := s.find(id)
	if err != nil {
		return Assistant{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	select {
	case s.changing <- struct{}{}:
		defer func() { <-s.changing }()
	case <-ctx.Done():
		return Assistant{}, errTimedOut
	}
	// The answer is the assistant as the list just sent has it, so it's
	// never older than an event sent before it, and the app can trust it
	// when nothing changed enough to send one.
	defer func() {
		for _, now := range s.publish(context.WithoutCancel(ctx)) {
			if err == nil && now.ID == a.ID {
				a = now
			}
		}
	}()

	// done goes by what the app shows: a paused open pill reads Muted, and a
	// start still has its voice to turn on.
	a, shown := s.look(ctx, d)
	switch {
	case done(shown):
		return a, nil
	case a.State == NotInstalled:
		return a, errkind.New(errkind.Unavailable, a.Name+" isn't installed")
	case a.State == Unavailable:
		return a, errkind.New(errkind.Unavailable, a.Problem)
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

// publish sends assistants.changed when the list differs from the last one
// sent, and returns the list.
func (s *Service) publish(ctx context.Context) []Assistant {
	s.publishing.Lock()
	defer s.publishing.Unlock()
	list := s.List(ctx)
	held := s.usagePaused(ctx)
	// A session that ended, by voice, on the Mac or as its device's mic went,
	// is over (owner.go); one held at a usage limit waits on its device.
	for _, a := range list {
		if !a.State.Active() && a.State != Unavailable && !held[a.ID] {
			s.finish(a.ID)
		}
	}
	if !slices.Equal(list, s.sent) {
		s.sent = list
		s.events.All(Changed{Assistants: list})
	}
	return list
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
// During a session its lines are the latest it showed, kept once they fade.
func (s *Service) read(ctx context.Context, d driver) Assistant {
	a, _ := s.look(ctx, d)
	return a
}

// look is read, with the state the app itself shows, before held.
func (s *Service) look(ctx context.Context, d driver) (a Assistant, shown State) {
	a = Assistant{ID: d.id(), Name: d.name(), Company: d.company()}
	shown, err := d.status(ctx)
	st := s.held(a.ID, shown)
	switch {
	case err != nil:
		a.State, a.Problem = Unavailable, err.Error()
		return a, shown
	case !st.Active():
		a.State = st
		s.lastMu.Lock()
		delete(s.last, a.ID)
		s.lastMu.Unlock()
		return a, shown
	}
	a.State = st
	now := d.lines(ctx)
	s.lastMu.Lock()
	defer s.lastMu.Unlock()
	if s.last == nil {
		s.last = map[string]lines{}
	}
	kept := s.last[a.ID]
	kept.action = cmp.Or(now.action, kept.action)
	kept.message = cmp.Or(now.message, kept.message)
	kept.heard = cmp.Or(now.heard, kept.heard)
	s.last[a.ID] = kept
	a.Action, a.Message, a.Heard = kept.action, kept.message, kept.heard
	return a, shown
}

// askAccess asks macOS for control an installed assistant lacks, as a
// device opens the Mac's screen: the user is watching it then, and on 27.3
// and later the ask may show nothing but lists the host where the steps the
// phone shows point. Asked once ever, then only watched for; never from a
// background read.
func (s *Service) askAccess(ctx context.Context) {
	if s.Permissions == nil {
		return
	}
	for _, d := range s.drivers {
		if a, ok := d.(asker); ok && a.needsAccess() {
			s.Permissions.AskOnce(ctx, permissions.IDAppControl)
			return
		}
	}
}

// Live is whether an assistant's session is running, as last read.
func (s *Service) Live() bool {
	s.publishing.Lock()
	defer s.publishing.Unlock()
	return slices.ContainsFunc(s.sent, func(a Assistant) bool { return a.State.Active() })
}

// ControlTargets is the apps the installed assistants need control of.
func (s *Service) ControlTargets() []string {
	var ids []string
	for _, d := range s.drivers {
		if a, ok := d.(asker); ok {
			ids = append(ids, a.controls()...)
		}
	}
	return ids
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
