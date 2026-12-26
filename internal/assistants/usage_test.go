package assistants

import (
	"context"
	"sync"
	"testing"

	"github.com/repogoapp/host/internal/testwait"
)

// held is the fake's usage hold, as Skydive's launcher shows one.
type held struct {
	mu        sync.Mutex
	paused    bool
	continues int
}

var holds sync.Map // *fake → *held

func holdOf(f *fake) *held {
	h, _ := holds.LoadOrStore(f, &held{})
	return h.(*held)
}

func (f *fake) usagePaused(context.Context) (string, bool) {
	h := holdOf(f)
	h.mu.Lock()
	defer h.mu.Unlock()
	return "Paused · 24% of weekly limit left", h.paused
}

func (f *fake) continueUsage(context.Context) error {
	h := holdOf(f)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.continues++
	h.paused = false
	return nil
}

func (h *held) set(paused bool) {
	h.mu.Lock()
	h.paused = paused
	h.mu.Unlock()
}

func (h *held) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.continues
}

// asks records each question and answers it from answer; a nil answer waits
// for the question to be withdrawn.
type asks struct {
	mu        sync.Mutex
	got       []UsagePause
	withdrawn int
	answer    *bool
}

func (a *asks) ask(ctx context.Context, p UsagePause) bool {
	a.mu.Lock()
	a.got = append(a.got, p)
	answer := a.answer
	a.mu.Unlock()
	if answer != nil {
		return *answer
	}
	<-ctx.Done()
	a.mu.Lock()
	a.withdrawn++
	a.mu.Unlock()
	return false
}

func (a *asks) counts() (asked, withdrawn int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.got), a.withdrawn
}

func usageService(t *testing.T, answer *bool) (*Service, *fake, *asks) {
	t.Helper()
	s, f, screens, _ := ownedService(t)
	a := &asks{answer: answer}
	s.OnUsagePause(a.ask)
	s.usage.ctx = t.Context()
	start(t, s, screens, "phone")
	return s, f, a
}

// A held session asks the device that started it once, and goes on at its yes.
func TestUsagePauseAsksItsDeviceAndContinues(t *testing.T) {
	yes := true
	s, f, a := usageService(t, &yes)
	hold := holdOf(f)
	hold.set(true)
	s.publish(t.Context())
	testwait.For(t, "the press", func() bool { return hold.count() == 1 })
	a.mu.Lock()
	got := a.got[0]
	a.mu.Unlock()
	if got.Device != "phone" || got.Assistant != "Fake" || got.Message != "Paused · 24% of weekly limit left" {
		t.Fatalf("asked %+v", got)
	}
	// Held again later is a new hold, asked about again.
	s.publish(t.Context())
	hold.set(true)
	s.publish(t.Context())
	testwait.For(t, "the second press", func() bool { return hold.count() == 2 })
}

// A no is not asked again while the same hold shows, and nothing is pressed.
func TestUsagePauseDeclinedIsAskedOnce(t *testing.T) {
	no := false
	s, f, a := usageService(t, &no)
	hold := holdOf(f)
	hold.set(true)
	s.publish(t.Context())
	testwait.For(t, "the answer", func() bool {
		s.usage.mu.Lock()
		defer s.usage.mu.Unlock()
		return s.usage.answered["fake"]
	})
	for range 3 {
		s.publish(t.Context())
	}
	if asked, _ := a.counts(); asked != 1 || hold.count() != 0 {
		t.Fatalf("asked %d times, pressed %d", asked, hold.count())
	}
}

// Going on at the Mac withdraws the question, and a session nobody started
// asks nobody.
func TestUsagePauseWithdrawnAndUnowned(t *testing.T) {
	s, f, a := usageService(t, nil)
	hold := holdOf(f)
	hold.set(true)
	s.publish(t.Context())
	testwait.For(t, "the question", func() bool { asked, _ := a.counts(); return asked == 1 })
	hold.set(false)
	s.publish(t.Context())
	testwait.For(t, "the withdrawal", func() bool { _, withdrawn := a.counts(); return withdrawn == 1 })
	if hold.count() != 0 {
		t.Fatal("a withdrawn question pressed Continue")
	}

	s.finish("fake")
	hold.set(true)
	s.publish(t.Context())
	if asked, _ := a.counts(); asked != 1 {
		t.Fatalf("a session with no device asked %d times", asked)
	}
}
