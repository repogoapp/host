package assistants

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/errkind"
)

// fake is an assistant whose app follows each ask at once.
type fake struct {
	mu      sync.Mutex
	state   State
	err     error // what status answers instead, when set
	said    string
	starts  int
	listens int
	leaves  int
	onStart func()
	idle    bool // muted, it shows only its open pill, as an idle Skydive does
	// wontPause is its app refusing to turn its hearing off.
	wontPause bool
}

func (*fake) company() string { return "example" }
func (*fake) id() string      { return "fake" }
func (*fake) name() string    { return "Fake" }

func (f *fake) status(context.Context) (State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state, f.err
}

func (f *fake) lines(context.Context) lines {
	f.mu.Lock()
	defer f.mu.Unlock()
	return lines{message: f.said}
}

func (f *fake) start(context.Context) error {
	if f.onStart != nil {
		f.onStart()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.starts++
	f.state = Listening
	return nil
}

func (f *fake) listen(_ context.Context, on bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listens++
	switch {
	case !on && f.wontPause:
		return errors.New("won't pause")
	case on:
		f.state = Listening
	case f.idle:
		f.state = Open
	default:
		f.state = Muted
	}
	return nil
}

func (f *fake) leave(ctx context.Context) error {
	f.mu.Lock()
	f.leaves++
	f.mu.Unlock()
	return f.listen(ctx, false)
}

func (f *fake) stop(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.state = Closed
	return nil
}

type sink struct{ sent []emit.Event }

func (s *sink) To(device.ID, emit.Event) error { return nil }
func (s *sink) All(ev emit.Event)              { s.sent = append(s.sent, ev) }

func TestAssistantCompany(t *testing.T) {
	if got := (skydive{}).company(); got != "openai" {
		t.Fatalf("Skydive company = %q", got)
	}
	events := &sink{}
	s := New(events, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.drivers = []driver{&fake{state: Closed}}
	ctx := t.Context()
	got, err := s.Get(ctx, "fake")
	if err != nil || got.Company != "example" {
		t.Fatalf("get: %+v, %v", got, err)
	}
	list := s.publish(ctx)
	if list[0].Company != got.Company || events.sent[0].(Changed).Assistants[0].Company != got.Company {
		t.Fatal("list and change must identify the same company as get")
	}
}

func TestStartStop(t *testing.T) {
	f, events := &fake{state: Closed}, &sink{}
	s := &Service{drivers: []driver{f}, events: events, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		changing: make(chan struct{}, 1)}
	ctx := context.Background()

	for range 2 {
		if a, err := s.Start(ctx, "fake", ""); err != nil || a.State != Listening {
			t.Fatalf("start: %+v, %v", a, err)
		}
	}
	if f.starts != 1 {
		t.Errorf("a second start asked the app again: %d starts", f.starts)
	}
	for range 2 {
		if a, err := s.Stop(ctx, "fake", ""); err != nil || a.State != Closed {
			t.Fatalf("stop: %+v, %v", a, err)
		}
	}
	// Each real change is sent once (start, stop); no-ops send nothing.
	if len(events.sent) != 2 {
		t.Errorf("sent %d events, want 2: %+v", len(events.sent), events.sent)
	}
	if _, err := s.Start(ctx, "nope", ""); !errors.Is(err, errkind.ErrNotFound) {
		t.Errorf("unknown id: %v", err)
	}
}

// Listen mutes and unmutes a running session, once each, and starts none.
func TestListen(t *testing.T) {
	f := &fake{state: Listening}
	s := &Service{drivers: []driver{f}, events: &sink{}, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		changing: make(chan struct{}, 1)}
	ctx := t.Context()
	for _, c := range []struct {
		on   bool
		want State
	}{{false, Muted}, {false, Muted}, {true, Listening}, {true, Listening}} {
		if a, err := s.Listen(ctx, "fake", c.on); err != nil || a.State != c.want {
			t.Fatalf("listen %t: %+v, %v", c.on, a, err)
		}
	}
	if f.listens != 2 {
		t.Errorf("asked the app %d times, want 2", f.listens)
	}
	for _, st := range []State{Closed, Open, NotRunning} {
		f.state = st
		if _, err := s.Listen(ctx, "fake", true); !errors.Is(err, errkind.ErrUnavailable) {
			t.Errorf("%s, listen: %v, want unavailable", st, err)
		}
		if a, err := s.Listen(ctx, "fake", false); err != nil || a.State != st {
			t.Errorf("%s, stop listening: %+v, %v", st, a, err)
		}
	}
	if f.listens != 2 {
		t.Error("asked an assistant with no session")
	}
}

// A paused session whose app shows only its open pill is still the session,
// its device's too, until the pill is closed.
func TestListenOffKeepsIdleSession(t *testing.T) {
	f, events := &fake{state: Closed, idle: true}, &sink{}
	s := New(events, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.drivers = []driver{f}
	ctx := t.Context()
	if _, err := s.Start(ctx, "fake", "phone"); err != nil {
		t.Fatal(err)
	}
	owned := func() bool {
		s.owned.mu.Lock()
		defer s.owned.mu.Unlock()
		_, ok := s.owned.by["fake"]
		return ok
	}
	for range 2 {
		if a, err := s.Listen(ctx, "fake", false); err != nil || a.State != Muted {
			t.Fatalf("pause: %+v, %v", a, err)
		}
		if a := s.publish(ctx)[0]; a.State != Muted || !owned() {
			t.Fatalf("while paused: %+v, owned %t", a, owned())
		}
		if a, err := s.Listen(ctx, "fake", true); err != nil || a.State != Listening {
			t.Fatalf("resume: %+v, %v", a, err)
		}
	}
	for _, ev := range events.sent {
		if st := ev.(Changed).Assistants[0].State; !st.Active() {
			t.Errorf("sent %s during the session", st)
		}
	}
	// Closed on the Mac while paused: over, and a later open pill isn't it.
	if _, err := s.Listen(ctx, "fake", false); err != nil {
		t.Fatal(err)
	}
	f.state = Closed
	if a := s.publish(ctx)[0]; a.State != Closed || owned() {
		t.Errorf("closed while paused: %+v, owned %t", a, owned())
	}
	f.state = Open
	if a := s.publish(ctx)[0]; a.State != Open {
		t.Errorf("opened later: %s, want open", a.State)
	}
}

// Starting a paused session turns its voice on, and a read on the way there
// still sees the session.
func TestStartResumesAPausedSession(t *testing.T) {
	f, events := &fake{state: Closed, idle: true}, &sink{}
	s := New(events, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.drivers = []driver{f}
	ctx := t.Context()
	if _, err := s.Start(ctx, "fake", "phone"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Listen(ctx, "fake", false); err != nil {
		t.Fatal(err)
	}
	f.onStart = func() {
		if a := s.publish(ctx)[0]; a.State != Muted {
			t.Errorf("while resuming: %s, want muted", a.State)
		}
	}
	if a, err := s.Start(ctx, "fake", "phone"); err != nil || a.State != Listening || f.starts != 2 {
		t.Fatalf("resume: %+v, %v, %d starts", a, err, f.starts)
	}
	for _, ev := range events.sent {
		if st := ev.(Changed).Assistants[0].State; !st.Active() {
			t.Errorf("sent %s during the session", st)
		}
	}
	f.state = Open
	if a := s.publish(ctx)[0]; a.State != Open {
		t.Errorf("still paused after resuming: %s", a.State)
	}
}

func TestStartNotInstalled(t *testing.T) {
	s := &Service{drivers: []driver{&fake{state: NotInstalled}}, events: &sink{},
		log: slog.New(slog.NewTextHandler(io.Discard, nil)), changing: make(chan struct{}, 1)}
	if _, err := s.Start(context.Background(), "fake", ""); err == nil {
		t.Error("started an assistant that isn't installed")
	}
}

// One assistant that can't be read is listed with why, and isn't acted on.
func TestUnreadable(t *testing.T) {
	s := &Service{drivers: []driver{&fake{err: errors.New("menu changed")}}, events: &sink{},
		log: slog.New(slog.NewTextHandler(io.Discard, nil)), changing: make(chan struct{}, 1)}
	list := s.List(context.Background())
	if len(list) != 1 || list[0].State != Unavailable || list[0].Problem != "menu changed" {
		t.Fatalf("list: %+v", list)
	}
	if _, err := s.Start(context.Background(), "fake", ""); !errors.Is(err, errkind.ErrUnavailable) {
		t.Errorf("start: %v", err)
	}
}

// A line that fades from the app stays the assistant's line until the session ends.
func TestLastLineHolds(t *testing.T) {
	f := &fake{state: Listening, said: "Recall the Boppr page"}
	s := New(&sink{}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.drivers = []driver{f}
	ctx := context.Background()
	if a, _ := s.Get(ctx, "fake"); a.Message != "Recall the Boppr page" {
		t.Fatalf("first read: %q", a.Message)
	}
	f.said = ""
	if a, _ := s.Get(ctx, "fake"); a.Message != "Recall the Boppr page" {
		t.Errorf("after it faded: %q", a.Message)
	}
	f.state = Closed
	s.Get(ctx, "fake")
	f.state = Listening
	if a, _ := s.Get(ctx, "fake"); a.Message != "" {
		t.Errorf("a new session kept the last one's line: %q", a.Message)
	}
}
