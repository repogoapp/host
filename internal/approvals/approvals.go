// Package approvals holds the yes-or-no questions the host asks the user on
// their phones, each open until a paired device answers it, it expires, or
// its asker stops waiting. In memory: a question only matters while someone
// waits on it, and a restart ends every waiter.
package approvals

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/errkind"
)

func init() {
	emit.Register(Changed{})
}

// Changed says an approval opened or was decided; a phone reads the list
// again (approvals.list), so it carries nothing and its order can't matter.
type Changed struct{}

func (Changed) Method() string { return "approvals.changed" }

// Approval is one open question, as the phone draws it.
type Approval struct {
	ID string `json:"id"`
	// Title is what will happen, as a question: "Ring Ada?".
	Title string `json:"title"`
	// Asker is who asks: an outside app's name ("Claude"), else the plugin.
	Asker  string `json:"asker"`
	Plugin string `json:"plugin,omitempty"`
	// Method is what will run, and Input exactly what it runs with, as
	// sent; the phone draws it, field by field, and never gets it cut short.
	Method string          `json:"method,omitempty"`
	Input  json.RawMessage `json:"input,omitempty"`
	// Milliseconds.
	OpenedAt  int64 `json:"opened_at"`
	ExpiresAt int64 `json:"expires_at"`
	// From is who asks, uniquely (an outside app's token id), for the cap on
	// how many one asker keeps open; never sent.
	From string `json:"-"`
}

// Decision is how an approval ended. Allowed is the only yes.
type Decision string

const (
	Allowed   Decision = "allowed"
	Denied    Decision = "denied"
	Expired   Decision = "expired"
	Cancelled Decision = "cancelled"
	// Busy is an asker with maxOpenPerAsker already open: never put on the
	// phones, so one app can't bury them in questions.
	Busy Decision = "busy"
)

// maxOpenPerAsker is how many approvals one asker may have open at once.
const maxOpenPerAsker = 3

// ErrNotFound is an approval that never was, or was decided too long ago to remember.
var ErrNotFound = errkind.New(errkind.NotFound, "that approval has ended")

// receiptFor is how long a decision is kept, so a retried tap gets the first answer.
const receiptFor = 5 * time.Minute

type Config struct {
	Events emit.Sink
	// Notify alerts the phones to a new approval.
	Notify func(Approval)
}

type Service struct {
	cfg Config
	now func() time.Time

	mu       sync.Mutex
	open     map[string]*entry
	receipts map[string]receipt
}

type entry struct {
	approval Approval
	done     chan struct{}
	decision Decision
}

type receipt struct {
	decision Decision
	at       time.Time
}

func New(cfg Config) *Service {
	return &Service{cfg: cfg, now: time.Now, open: map[string]*entry{}, receipts: map[string]receipt{}}
}

// Ask opens a, waits until a device answers it, wait passes or ctx ends, and
// answers how it ended. Every way out but a device's Allow is a no.
func (s *Service) Ask(ctx context.Context, a Approval, wait time.Duration) Decision {
	now := s.now()
	a.ID, a.OpenedAt, a.ExpiresAt = "apr_"+randomHex(12), now.UnixMilli(), now.Add(wait).UnixMilli()
	e := &entry{approval: a, done: make(chan struct{})}
	s.mu.Lock()
	if a.From != "" && s.openFromLocked(a.From) >= maxOpenPerAsker {
		s.mu.Unlock()
		return Busy
	}
	s.open[a.ID] = e
	s.mu.Unlock()
	s.cfg.Events.All(Changed{})
	s.cfg.Notify(a)

	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-e.done:
	case <-timer.C:
		s.decide(a.ID, Expired)
	case <-ctx.Done():
		s.decide(a.ID, Cancelled)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return e.decision
}

// List is every open approval, oldest first.
func (s *Service) List() []Approval {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Approval, 0, len(s.open))
	for _, e := range s.open {
		out = append(out, e.approval)
	}
	slices.SortFunc(out, func(a, b Approval) int { return int(a.OpenedAt - b.OpenedAt) })
	return out
}

// Answer decides id. One already decided answers its first decision without
// error, so a retried tap is fine; one past its expiry, not yet swept, is
// Expired whatever the tap.
func (s *Service) Answer(id string, allow bool) (Decision, error) {
	decision := Denied
	if allow {
		decision = Allowed
	}
	s.mu.Lock()
	if e, ok := s.open[id]; ok && s.now().UnixMilli() >= e.approval.ExpiresAt {
		decision = Expired
	}
	s.mu.Unlock()
	return s.decide(id, decision)
}

// decide is the one way an approval ends: the first decision wins, and the
// rest find it already decided.
func (s *Service) decide(id string, d Decision) (Decision, error) {
	s.mu.Lock()
	s.pruneLocked()
	e, ok := s.open[id]
	if !ok {
		r, known := s.receipts[id]
		s.mu.Unlock()
		if !known {
			return "", ErrNotFound
		}
		return r.decision, nil
	}
	delete(s.open, id)
	e.decision = d
	s.receipts[id] = receipt{decision: d, at: s.now()}
	close(e.done)
	s.mu.Unlock()
	s.cfg.Events.All(Changed{})
	return d, nil
}

func (s *Service) openFromLocked(from string) int {
	n := 0
	for _, e := range s.open {
		if e.approval.From == from {
			n++
		}
	}
	return n
}

func (s *Service) pruneLocked() {
	for id, r := range s.receipts {
		if s.now().Sub(r.at) > receiptFor {
			delete(s.receipts, id)
		}
	}
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
