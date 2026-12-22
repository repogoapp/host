package assistants

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/testwait"
)

// screensFake is which devices show the Mac, as the screens manager says.
type screensFake struct {
	mu    sync.Mutex
	shown map[string]bool
}

func (s *screensFake) shows(device string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shown[device]
}

// set changes what a device shows and tells the service, as the manager does.
func (s *screensFake) set(svc *Service, device string, open bool) {
	s.mu.Lock()
	s.shown[device] = open
	s.mu.Unlock()
	svc.DeviceShows(device, open)
}

// told is every notice the service gave, as "device assistant".
type told struct {
	mu    sync.Mutex
	items []string
}

func (t *told) add(l Left) {
	t.mu.Lock()
	what := " stopped"
	if l.Paused {
		what = " paused"
	}
	t.items = append(t.items, l.Device+" "+l.Assistant+what)
	t.mu.Unlock()
}

func (t *told) count() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.items)
}

func ownedService(t *testing.T) (*Service, *fake, *screensFake, *told) {
	t.Helper()
	f := &fake{state: Closed}
	screens := &screensFake{shown: map[string]bool{}}
	s := &Service{drivers: []driver{f}, events: &sink{}, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		changing: make(chan struct{}, 1),
		owned:    ownership{grace: 30 * time.Millisecond, by: map[string]owner{}, pending: map[string]*time.Timer{}}}
	s.WatchDevices(screens.shows)
	notices := &told{}
	s.OnOwnerLeft(notices.add)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.pausesWith(ctx)
	return s, f, screens, notices
}

func (f *fake) now() State {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.state
}

// endsItself is the assistant ending its own session, as Skydive does when
// the device's mic leaves the Mac; publish then sees it.
func (f *fake) endsItself(s *Service) {
	f.mu.Lock()
	f.state = Closed
	f.mu.Unlock()
	s.publish(context.Background())
}

// sessionOf is the session's device and whether a stop waits on it.
func sessionOf(s *Service) (string, bool) {
	s.owned.mu.Lock()
	defer s.owned.mu.Unlock()
	return s.owned.by["fake"].device, s.owned.pending["fake"] != nil
}

func start(t *testing.T, s *Service, screens *screensFake, device string) {
	t.Helper()
	screens.set(s, "phone", true)
	if _, err := s.Start(context.Background(), "fake", device); err != nil {
		t.Fatal(err)
	}
}

// Left and never back: the host pauses it after the grace and tells it once.
func TestGracePauseTells(t *testing.T) {
	s, f, screens, notices := ownedService(t)
	start(t, s, screens, "phone")
	screens.set(s, "phone", false)
	if f.now() != Listening {
		t.Fatal("paused at once; the grace should come first")
	}
	testwait.For(t, "the session to pause", func() bool { return f.now() == Muted })
	testwait.For(t, "the device to be told", func() bool { return notices.count() == 1 })
	if notices.items[0] != "phone Fake paused" {
		t.Errorf("told %q", notices.items[0])
	}
	testwait.For(t, "the wait to end", func() bool { _, waiting := sessionOf(s); return !waiting })
	if by, _ := sessionOf(s); by != "phone" {
		t.Errorf("owned by %q while paused, want phone", by)
	}
	// Closed on the Mac later: nothing to do with the device's leaving.
	f.endsItself(s)
	if notices.count() != 1 {
		t.Error("told again of a session it left paused")
	}
}

// Back, resumed and left again: paused and told again.
func TestResumedSessionPausesAgain(t *testing.T) {
	s, f, screens, notices := ownedService(t)
	start(t, s, screens, "phone")
	screens.set(s, "phone", false)
	testwait.For(t, "the first pause", func() bool { return notices.count() == 1 })
	screens.set(s, "phone", true)
	if _, err := s.Listen(context.Background(), "fake", true); err != nil {
		t.Fatal(err)
	}
	screens.set(s, "phone", false)
	testwait.For(t, "the second pause", func() bool { return f.now() == Muted && notices.count() == 2 })
}

// Paused by hand before the device leaves: left as it is, with nothing to say.
func TestLeavingPausedIsSilent(t *testing.T) {
	s, f, screens, notices := ownedService(t)
	f.idle = true
	start(t, s, screens, "phone")
	if _, err := s.Listen(context.Background(), "fake", false); err != nil {
		t.Fatal(err)
	}
	a, err := s.Stop(context.Background(), "fake", "phone")
	if err != nil || a.State != Muted || f.now() != Open {
		t.Errorf("after leaving: %+v, %v, app %s; want muted, still open", a, err, f.now())
	}
	// Muted by its mic button, its voice would stay connected with nobody there.
	if f.hushes != 1 {
		t.Errorf("its voice turned off %d times, want once", f.hushes)
	}
	if notices.count() != 0 {
		t.Error("told of a pause it made itself")
	}
}

// One that can't be paused stops rather than going on listening.
func TestLeavingStopsWhatWontPause(t *testing.T) {
	s, f, screens, notices := ownedService(t)
	start(t, s, screens, "phone")
	f.wontPause = true
	if _, err := s.Stop(context.Background(), "fake", "phone"); err != nil {
		t.Fatal(err)
	}
	if f.now() != Closed || notices.count() != 1 || notices.items[0] != "phone Fake stopped" {
		t.Errorf("app %s, told %v; want closed and told it stopped", f.now(), notices.items)
	}
}

// The assistant ends itself as the device's mic goes: told at once, once.
func TestEndingItselfWhileAwayTells(t *testing.T) {
	s, f, screens, notices := ownedService(t)
	start(t, s, screens, "phone")
	screens.set(s, "phone", false)
	f.endsItself(s)
	f.endsItself(s)
	if notices.count() != 1 {
		t.Errorf("told %d times, want once", notices.count())
	}
	if _, waiting := sessionOf(s); waiting {
		t.Error("a stop still waits on a session that ended")
	}
}

// The device says it's leaving (closing Remote Desktop), before or after its
// stream closes: paused at once, still open, and told once.
func TestLeavingPauses(t *testing.T) {
	for _, streamFirst := range []bool{false, true} {
		s, f, screens, notices := ownedService(t)
		start(t, s, screens, "phone")
		if streamFirst {
			screens.set(s, "phone", false)
		}
		if _, err := s.Stop(context.Background(), "fake", "phone"); err != nil {
			t.Fatal(err)
		}
		if f.now() != Muted {
			t.Errorf("stream closed first %t: %s, want muted", streamFirst, f.now())
		}
		screens.set(s, "phone", false)
		testwait.For(t, "the wait to end", func() bool { _, waiting := sessionOf(s); return !waiting })
		if notices.count() != 1 {
			t.Errorf("stream closed first %t: told %d times, want once", streamFirst, notices.count())
		}
	}
}

// A stop the device asks for while it stays on the Mac: nothing to say.
func TestStopWhileShowingIsSilent(t *testing.T) {
	s, _, screens, notices := ownedService(t)
	start(t, s, screens, "phone")
	if _, err := s.Stop(context.Background(), "fake", ""); err != nil {
		t.Fatal(err)
	}
	screens.set(s, "phone", false)
	if notices.count() != 0 {
		t.Errorf("told of a stop it asked for while connected")
	}
}

// A reconnect: the stream closes and another opens within the grace.
func TestReconnectKeeps(t *testing.T) {
	s, _, screens, notices := ownedService(t)
	start(t, s, screens, "phone")
	screens.set(s, "phone", false)
	if _, waiting := sessionOf(s); !waiting {
		t.Fatal("no stop waiting after its device left")
	}
	screens.set(s, "phone", true)
	if by, waiting := sessionOf(s); by != "phone" || waiting {
		t.Errorf("after the reconnect: owner %q, stop waiting %t; want phone, none", by, waiting)
	}
	if notices.count() != 0 {
		t.Error("told of a session still running")
	}
}

// Started on the Mac, by an agent or the command line: nobody's, so no
// device leaving stops it or hears of it.
func TestNobodysSessionStays(t *testing.T) {
	s, f, screens, notices := ownedService(t)
	start(t, s, screens, "")
	if owned, _ := sessionOf(s); owned != "" {
		t.Errorf("owned by %q", owned)
	}
	screens.set(s, "phone", false)
	f.endsItself(s)
	if notices.count() != 0 {
		t.Error("a device heard of a session that wasn't its")
	}
}

// A start that lands while its device's stream is between connections: the
// device's all the same, waiting at once, and its stream opening keeps it.
func TestStartBetweenStreamsIsOwned(t *testing.T) {
	s, _, screens, _ := ownedService(t)
	screens.set(s, "phone", true)
	screens.set(s, "phone", false)
	if _, err := s.Start(context.Background(), "fake", "phone"); err != nil {
		t.Fatal(err)
	}
	if by, waiting := sessionOf(s); by != "phone" || !waiting {
		t.Fatalf("owner %q, stop waiting %t; want phone, waiting", by, waiting)
	}
	screens.set(s, "phone", true)
	if _, waiting := sessionOf(s); waiting {
		t.Error("its stream opened, but a stop still waits")
	}
	// Never back: paused after the grace, and told.
	s2, f2, screens2, notices2 := ownedService(t)
	screens2.set(s2, "phone", false)
	if _, err := s2.Start(context.Background(), "fake", "phone"); err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "the session to pause", func() bool { return f2.now() == Muted })
	testwait.For(t, "the device to be told", func() bool { return notices2.count() == 1 })
}
