// Package approvals holds the questions the host asks the user on their
// phones: a choice among options, with an optional card to fill in. Each is
// open until a paired device answers it, it expires, or its asker stops
// waiting. Each is saved as it opens (Store), so an answer is checked against
// the host's own copy and lands once; a restart ends every waiter.
package approvals

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/randhex"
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
	Asker string `json:"asker"`
	// Method is the call that waits, and Input the caller's input exactly as
	// sent; the phone draws it, field by field, and never gets it cut short.
	Method string          `json:"method,omitempty"`
	Input  json.RawMessage `json:"input,omitempty"`
	// Path is the project the question is about, when it is about one.
	Path string `json:"path,omitempty"`
	// Options are the answers, in the asker's order; Allow and Deny when it
	// gave none, and never without a way out.
	Options []Option `json:"options"`
	// Card is the sheet's body, as card markup: what the asker shows or asks
	// for. Its state comes back with the answer.
	Card string `json:"card,omitempty"`
	// Milliseconds.
	OpenedAt  int64 `json:"opened_at"`
	ExpiresAt int64 `json:"expires_at"`
	// From is who asks, uniquely (an outside app's token id), for the cap on
	// how many one asker keeps open; never sent.
	From string `json:"-"`
	// To is the one device asked, the one whose tap raised the question:
	// only it sees, answers and is alerted. Empty is every device. Never sent.
	To string `json:"-"`
}

// Option is one answer. The first without a role is the sheet's main button.
type Option struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// Role is "cancel" for the way out, "destructive" for one drawn as a
	// warning, else empty.
	Role string `json:"role,omitempty"`
}

const (
	RoleCancel      = "cancel"
	RoleDestructive = "destructive"

	maxOptions     = 6
	maxOptionLabel = 40
	// maxCard is a card's limit everywhere it is drawn.
	maxCard = 64 << 10
)

// ErrInvalid is a question the phones can't be asked, or an answer that isn't
// one of its options.
var ErrInvalid = errkind.New(errkind.Invalid, "approval")

// Answer is how an approval ended and, when a device answered it, what it
// picked and the card's state as text by name.
type Answer struct {
	Decision Decision          `json:"decision"`
	Option   string            `json:"option,omitempty"`
	State    map[string]string `json:"state,omitempty"`
	// By is the device that answered.
	By string `json:"by,omitempty"`
	// Problems is what is wrong with a refused answer, by field name.
	Problems map[string]string `json:"field_errors,omitempty"`
}

// ListResult is every open approval, oldest first.
type ListResult struct {
	Approvals []Approval `json:"approvals" wire:"array"`
}

// AnswerParams is a phone's answer: one of the approval's options, and the
// state of its card as text by name.
type AnswerParams struct {
	ID     string            `json:"id"`
	Option string            `json:"option"`
	State  map[string]string `json:"state,omitempty"`
}

// AnswerResult is how the approval ended and the option picked, the first
// answer's when it was already decided.
type AnswerResult struct {
	Decision Decision `json:"decision"`
	Option   string   `json:"option,omitempty"`
	// By is the device that answered, for the others to say where.
	By string `json:"by,omitempty"`
	// FieldErrors is what to fix when the decision is invalid: the approval is
	// still open.
	FieldErrors map[string]string `json:"field_errors,omitempty"`
}

// Decision is how an approval ended. Allowed is a device picking an option
// that isn't the way out, Denied one that is; the rest are no answer at all.
type Decision string

const (
	Allowed   Decision = "allowed"
	Denied    Decision = "denied"
	Expired   Decision = "expired"
	Cancelled Decision = "cancelled"
	// Invalid is an answer whose values the card's fields don't accept: the
	// approval stays open, and Problems says what to fix.
	Invalid Decision = "invalid"
	// Busy is an asker with maxOpenPerAsker already open: never put on the
	// phones, so one app can't bury them in questions.
	Busy Decision = "busy"
)

// maxOpenPerAsker is how many approvals one asker may have open at once.
const maxOpenPerAsker = 3

// ErrNotFound is an approval that never was, or ended too long ago to be kept.
var ErrNotFound = errkind.New(errkind.NotFound, "that approval has ended")

// Config is everything the service touches. Every field is required.
type Config struct {
	Events emit.Sink
	// Notify alerts the phones to a new approval.
	Notify func(Approval)
	// Store keeps each approval and how it ended.
	Store *Store
	Log   *slog.Logger
}

type Service struct {
	cfg Config
	now func() time.Time

	mu   sync.Mutex
	open map[string]*entry
}

type entry struct {
	approval Approval
	// fields are what the card collects, read once as the question opened.
	fields []field
	done   chan struct{}
	answer Answer
}

func New(cfg Config) *Service {
	return &Service{cfg: cfg, now: time.Now, open: map[string]*entry{}}
}

// Ask opens a, waits until a device answers it, wait passes or ctx ends, and
// answers how it ended. Every way out but a device's pick is no answer.
func (s *Service) Ask(ctx context.Context, a Approval, wait time.Duration) (Answer, error) {
	options, err := checked(a)
	if err != nil {
		return Answer{}, err
	}
	fields, err := cardFields(a.Card)
	if err != nil {
		return Answer{}, err
	}
	now := s.now()
	a.ID, a.OpenedAt, a.ExpiresAt, a.Options = "apr_"+randhex.New(12), now.UnixMilli(), now.Add(wait).UnixMilli(), options
	e := &entry{approval: a, fields: fields, done: make(chan struct{})}
	s.mu.Lock()
	if a.From != "" && s.openFromLocked(a.From) >= maxOpenPerAsker {
		s.mu.Unlock()
		return Answer{Decision: Busy}, nil
	}
	if err := s.cfg.Store.add(a); err != nil {
		s.mu.Unlock()
		return Answer{}, err
	}
	s.open[a.ID] = e
	s.mu.Unlock()
	s.cfg.Events.All(Changed{})
	s.cfg.Notify(a)

	timer := time.NewTimer(wait)
	defer timer.Stop()
	var ended Decision
	select {
	case <-e.done:
		return s.collect(e), nil
	case <-timer.C:
		ended = Expired
	case <-ctx.Done():
		ended = Cancelled
	}
	_, err = s.end(func() (Answer, bool, error) {
		// A device's answer landed as this fired: it stands, and writing
		// again could only fail.
		if s.open[a.ID] != e {
			return e.answer, false, nil
		}
		ended, changed, err := s.endLocked(a.ID, Answer{Decision: ended})
		if err != nil {
			// This waiter is leaving: nothing may find the approval to answer.
			delete(s.open, a.ID)
			changed = true
		}
		return ended, changed, err
	})
	if err != nil {
		// The store can't say how it ended, so neither can this: the asker
		// hears the failure, and no later tap finds the approval to answer.
		return Answer{}, err
	}
	// Closed by whichever decision the store took, which may not be this one.
	<-e.done
	return s.collect(e), nil
}

// collect is e's answer, marked as taken by its asker.
func (s *Service) collect(e *entry) Answer {
	if err := s.cfg.Store.collected(e.approval.ID, s.now()); err != nil {
		s.cfg.Log.Warn("approvals: couldn't mark an answer collected", "id", e.approval.ID, "err", err)
	}
	return e.answer
}

// checked is a's options as the phones get them: Allow and Deny when it has
// none, and a Cancel added when none is the way out.
func checked(a Approval) ([]Option, error) {
	if a.Title == "" {
		return nil, ErrInvalid.Errorf("a question needs a title")
	}
	if len(a.Card) > maxCard {
		return nil, ErrInvalid.Errorf("the card is over %d bytes", maxCard)
	}
	if len(a.Options) == 0 {
		return []Option{{ID: "allow", Label: "Allow"}, {ID: "deny", Label: "Deny", Role: RoleCancel}}, nil
	}
	options := slices.Clone(a.Options)
	seen, out := map[string]bool{}, false
	for _, o := range options {
		switch {
		case o.ID == "" || o.Label == "":
			return nil, ErrInvalid.Errorf("an option needs an id and a label")
		case seen[o.ID]:
			return nil, ErrInvalid.Errorf("two options share the id %q", o.ID)
		case len(o.Label) > maxOptionLabel:
			return nil, ErrInvalid.Errorf("the label %q is over %d characters", o.Label, maxOptionLabel)
		case o.Role != "" && o.Role != RoleCancel && o.Role != RoleDestructive:
			return nil, ErrInvalid.Errorf("an option's role is cancel or destructive, not %q", o.Role)
		}
		seen[o.ID] = true
		out = out || o.Role == RoleCancel
	}
	if !out {
		if seen["cancel"] {
			return nil, ErrInvalid.Errorf("the option cancel needs the cancel role")
		}
		options = append(options, Option{ID: "cancel", Label: "Cancel", Role: RoleCancel})
	}
	if len(options) > maxOptions {
		return nil, ErrInvalid.Errorf("a question takes up to %d options", maxOptions)
	}
	return options, nil
}

// List is every open approval device may answer, oldest first.
func (s *Service) List(device string) ListResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Approval, 0, len(s.open))
	for _, e := range s.open {
		if e.approval.asks(device) {
			out = append(out, e.approval)
		}
	}
	slices.SortFunc(out, func(a, b Approval) int { return int(a.OpenedAt - b.OpenedAt) })
	return ListResult{Approvals: out}
}

// Answer decides the question for the device by, with one of its options and the
// card's state, checked against the approval as the host saved it. Values the
// card's fields don't accept leave it open (Invalid). One already decided
// answers its first answer without error, so a retried tap is fine; one past
// its expiry, not yet swept, is Expired whatever the tap.
func (s *Service) Answer(by string, p AnswerParams) (AnswerResult, error) {
	answer, err := s.end(func() (Answer, bool, error) {
		e, ok := s.open[p.ID]
		if !ok {
			a, err := s.cfg.Store.ended(p.ID)
			return a, false, err
		}
		if !e.approval.asks(by) {
			// Another device's question is none this one ever saw.
			return Answer{}, false, ErrNotFound
		}
		i := slices.IndexFunc(e.approval.Options, func(o Option) bool { return o.ID == p.Option })
		switch {
		case s.now().UnixMilli() >= e.approval.ExpiresAt:
			return s.endLocked(p.ID, Answer{Decision: Expired})
		case i < 0:
			return Answer{}, false, ErrInvalid.Errorf("%q isn't one of its options", p.Option)
		case e.approval.Options[i].Role == RoleCancel:
			// The way out carries nothing the user typed.
			return s.endLocked(p.ID, Answer{Decision: Denied, Option: p.Option, By: by})
		}
		clean, wrong := accepted(e.fields, p.State)
		if len(wrong) > 0 {
			return Answer{Decision: Invalid, Problems: wrong}, false, nil
		}
		return s.endLocked(p.ID, Answer{Decision: Allowed, Option: p.Option, State: clean, By: by})
	})
	// Only the asker receives submitted values, even when another device retries.
	return AnswerResult{Decision: answer.Decision, Option: answer.Option, By: answer.By, FieldErrors: answer.Problems}, err
}

// end runs work under the lock, from its check to the store's write, so
// nothing ends an approval between an answer passing and landing; the phones
// are told after, outside it.
func (s *Service) end(work func() (a Answer, changed bool, err error)) (Answer, error) {
	s.mu.Lock()
	a, changed, err := work()
	s.mu.Unlock()
	if changed {
		s.cfg.Events.All(Changed{})
	}
	return a, err
}

// endLocked is the one way an approval ends. The store settles it once: the
// first decision wins and the rest are answered with it. Its waiter is told
// how the store has it, even when another process ended it first. changed
// reports that an open approval left the list. When the store fails the
// approval stays open, so a retried tap or its expiry can still end it.
func (s *Service) endLocked(id string, a Answer) (ended Answer, changed bool, err error) {
	ended, _, err = s.cfg.Store.settle(id, a, s.now())
	if err != nil {
		return Answer{}, false, err
	}
	e := s.open[id]
	delete(s.open, id)
	if e != nil {
		e.answer = ended
		close(e.done)
	}
	return ended, e != nil, nil
}

// asks reports whether device is one a puts its question to.
func (a Approval) asks(device string) bool { return a.To == "" || a.To == device }

func (s *Service) openFromLocked(from string) int {
	n := 0
	for _, e := range s.open {
		if e.approval.From == from {
			n++
		}
	}
	return n
}
