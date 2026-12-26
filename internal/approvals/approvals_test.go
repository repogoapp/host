package approvals

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
)

// countingSink counts the events sent to everyone.
type countingSink struct{ n atomic.Int32 }

func (c *countingSink) To(device.ID, emit.Event) error { return nil }
func (c *countingSink) All(emit.Event)                 { c.n.Add(1) }

func newService(t *testing.T) (*Service, *countingSink, chan Approval) {
	t.Helper()
	sink := &countingSink{}
	notified := make(chan Approval, 4)
	store, err := OpenStore(filepath.Join(t.TempDir(), "approvals.db"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return New(Config{
		Events: sink, Notify: func(a Approval) { notified <- a }, Store: store,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}), sink, notified
}

// asked is how Ask ended, for a question the phones can be asked.
func asked(s *Service, ctx context.Context, a Approval, wait time.Duration) Decision {
	answer, _ := s.Ask(ctx, a, wait)
	return answer.Decision
}

// tap answers id as a phone's Allow or Deny does.
func tap(s *Service, id string, allow bool) (Decision, error) {
	option := "deny"
	if allow {
		option = "allow"
	}
	answer, err := s.Answer("phone", AnswerParams{ID: id, Option: option})
	return answer.Decision, err
}

// ask runs Ask in the background and answers the approval the phone saw.
func ask(s *Service, notified chan Approval, wait time.Duration) (Approval, chan Decision) {
	got := make(chan Decision, 1)
	go func() { got <- asked(s, context.Background(), Approval{Title: "Ring Ada?", Asker: "Claude"}, wait) }()
	return <-notified, got
}

func TestAllowAndDeny(t *testing.T) {
	s, sink, notified := newService(t)
	for allow, want := range map[bool]Decision{true: Allowed, false: Denied} {
		a, got := ask(s, notified, time.Minute)
		if list := s.List("").Approvals; len(list) != 1 || list[0].ID != a.ID || list[0].Title != "Ring Ada?" {
			t.Fatalf("list %+v", list)
		}
		if d, err := tap(s, a.ID, allow); err != nil || d != want {
			t.Fatalf("answer: %v %v", d, err)
		}
		if d := <-got; d != want {
			t.Fatalf("asker got %v, want %v", d, want)
		}
		if len(s.List("").Approvals) != 0 {
			t.Fatal("a decided approval is still open")
		}
	}
	if n := sink.n.Load(); n != 4 {
		t.Fatalf("%d changed events, want an open and a decide each", n)
	}
}

// A question for one device is only that device's to see and answer.
func TestOneDevicesQuestion(t *testing.T) {
	s, _, notified := newService(t)
	got := make(chan Answer, 1)
	go func() {
		answer, _ := s.Ask(t.Context(), Approval{Title: "Delete it?", Asker: "lab", To: "air"}, time.Minute)
		got <- answer
	}()
	a := <-notified
	for device, sees := range map[string]int{"air": 1, "pixel": 0, "": 0} {
		if n := len(s.List(device).Approvals); n != sees {
			t.Errorf("%q lists %d, want %d", device, n, sees)
		}
	}
	var saved string
	if err := s.cfg.Store.db.QueryRow(`SELECT device_id FROM approvals WHERE id = ?`, a.ID).Scan(&saved); err != nil || saved != "air" {
		t.Fatalf("saved for %q, %v", saved, err)
	}
	if _, err := s.Answer("pixel", AnswerParams{ID: a.ID, Option: "allow"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("another device's answer: %v", err)
	}
	if r, err := s.Answer("air", AnswerParams{ID: a.ID, Option: "allow"}); err != nil || r.Decision != Allowed {
		t.Fatalf("its own answer: %+v %v", r, err)
	}
	if answer := <-got; answer.Decision != Allowed || answer.By != "air" {
		t.Fatalf("the asker got %+v", answer)
	}
}

// A retried tap gets the first decision; a second, different tap can't change it.
func TestFirstAnswerWins(t *testing.T) {
	s, _, notified := newService(t)
	a, got := ask(s, notified, time.Minute)
	var wg sync.WaitGroup
	decisions := make([]Decision, 8)
	for i := range decisions {
		wg.Add(1)
		go func() {
			defer wg.Done()
			decisions[i], _ = tap(s, a.ID, i%2 == 0)
		}()
	}
	wg.Wait()
	first := <-got
	for _, d := range decisions {
		if d != first {
			t.Fatalf("answers %v disagree with %v", decisions, first)
		}
	}
}

func TestExpiresAndCancels(t *testing.T) {
	s, _, notified := newService(t)
	_, got := ask(s, notified, 20*time.Millisecond)
	if d := <-got; d != Expired {
		t.Fatalf("an unanswered approval ended %v", d)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan Decision, 1)
	go func() { done <- asked(s, ctx, Approval{Title: "x"}, time.Minute) }()
	a := <-notified
	cancel()
	if d := <-done; d != Cancelled {
		t.Fatalf("a cancelled asker got %v", d)
	}
	if d, err := tap(s, a.ID, true); err != nil || d != Cancelled {
		t.Fatalf("an Allow after the asker left: %v %v", d, err)
	}
}

// An Allow that lands after the expiry, before the timer ran, is Expired.
func TestAllowAfterExpiryIsExpired(t *testing.T) {
	s, _, notified := newService(t)
	now := time.Now()
	s.now = func() time.Time { return now }
	a, got := ask(s, notified, time.Minute)
	s.mu.Lock()
	now = now.Add(2 * time.Minute)
	s.mu.Unlock()
	if d, _ := tap(s, a.ID, true); d != Expired {
		t.Fatalf("a late Allow was %v", d)
	}
	if d := <-got; d != Expired {
		t.Fatalf("asker got %v", d)
	}
}

func TestUnknownApproval(t *testing.T) {
	s, _, _ := newService(t)
	if _, err := tap(s, "apr_nope", true); err != ErrNotFound {
		t.Fatalf("answer of an unknown approval: %v", err)
	}
}

// One asker keeps at most maxOpenPerAsker open: the next is Busy at once and
// never reaches the phones; another asker still gets through.
func TestOneAskerCantBuryThePhones(t *testing.T) {
	s, _, notified := newService(t)
	for range maxOpenPerAsker {
		go s.Ask(context.Background(), Approval{Title: "x", From: "app-1"}, time.Minute)
		<-notified
	}
	if d := asked(s, context.Background(), Approval{Title: "x", From: "app-1"}, time.Minute); d != Busy {
		t.Fatalf("one over the cap got %v", d)
	}
	go s.Ask(context.Background(), Approval{Title: "x", From: "app-2"}, time.Minute)
	select {
	case <-notified:
	case <-time.After(time.Second):
		t.Fatal("another asker was held back")
	}
}

// A question with its own options is answered by one of them: the card's
// state comes back with the pick, the way out carries none, and an option it
// doesn't have is refused and leaves it open.
func TestOptionsAndState(t *testing.T) {
	s, _, notified := newService(t)
	question := Approval{
		Title: "Name the new environment", Asker: "Environments", Card: `<Input name="name"/>`,
		Options: []Option{{ID: "create", Label: "Create"}, {ID: "later", Label: "Not now", Role: RoleCancel}},
	}
	for option, want := range map[string]Answer{
		"create": {Decision: Allowed, Option: "create", State: map[string]string{"name": "Studio"}, By: "phone"},
		"later":  {Decision: Denied, Option: "later", By: "phone"},
	} {
		got := make(chan Answer, 1)
		go func() {
			a, _ := s.Ask(context.Background(), question, time.Minute)
			got <- a
		}()
		open := <-notified
		if len(open.Options) != 2 || open.Card != question.Card {
			t.Fatalf("the phones got %+v", open)
		}
		if _, err := s.Answer("phone", AnswerParams{ID: open.ID, Option: "allow"}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("an option it doesn't have: %v", err)
		}
		if _, err := s.Answer("phone", AnswerParams{ID: open.ID, Option: option, State: map[string]string{"name": "Studio"}}); err != nil {
			t.Fatal(err)
		}
		if a := <-got; !reflect.DeepEqual(a, want) {
			t.Fatalf("%s: asker got %+v, want %+v", option, a, want)
		}
	}
}

// Every question has a way out: Allow and Deny with no options, and a Cancel
// added to options that have none. One the phones can't draw is refused.
func TestOptionsAreChecked(t *testing.T) {
	if o, err := checked(Approval{Title: "x"}); err != nil || len(o) != 2 || o[1].Role != RoleCancel {
		t.Fatalf("no options: %+v %v", o, err)
	}
	o, err := checked(Approval{Title: "x", Options: []Option{{ID: "go", Label: "Go"}}})
	if err != nil || len(o) != 2 || o[1] != (Option{ID: "cancel", Label: "Cancel", Role: RoleCancel}) {
		t.Fatalf("no way out: %+v %v", o, err)
	}
	for name, a := range map[string]Approval{
		"no title":     {},
		"no label":     {Title: "x", Options: []Option{{ID: "go"}}},
		"shared id":    {Title: "x", Options: []Option{{ID: "go", Label: "Go"}, {ID: "go", Label: "Again"}}},
		"unknown role": {Title: "x", Options: []Option{{ID: "go", Label: "Go", Role: "primary"}}},
	} {
		if _, err := checked(a); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A card's fields are checked against the host's own copy: a value its field
// doesn't accept leaves the approval open and names the field, and the same
// tap with good values then lands.
func TestBadValuesLeaveItOpen(t *testing.T) {
	s, _, notified := newService(t)
	question := Approval{
		Title: "Book seats", Asker: "Seats",
		Options: []Option{{ID: "book", Label: "Book"}},
		Card: `<Input name="name" required="true"/>` +
			`<Input name="seats" type="number" required="true" min="5" max="12"/>` +
			`<Select name="region" options="us-east|eu-west" value="us-east"/>` +
			`<Toggle name="public" label="Public link" value="false"/>`,
	}
	got := make(chan Answer, 1)
	go func() {
		a, _ := s.Ask(context.Background(), question, time.Minute)
		got <- a
	}()
	open := <-notified

	bad, err := s.Answer("phone", AnswerParams{ID: open.ID, Option: "book", State: map[string]string{
		"name": " ", "seats": "13", "region": "mars", "public": "false", "extra": "x",
	}})
	want := map[string]string{
		"name": "Required", "seats": "At most 12", "region": "Not one of the choices", "extra": "Not a field of this question",
	}
	if err != nil || bad.Decision != Invalid || !reflect.DeepEqual(bad.FieldErrors, want) {
		t.Fatalf("a bad answer: %+v %v", bad, err)
	}
	if len(s.List("").Approvals) != 1 {
		t.Fatal("a refused answer closed the approval")
	}
	// The way out skips the rules; here the user fixes the values instead.
	good := map[string]string{"name": "Ada", "seats": "7", "region": "eu-west", "public": "true"}
	// What reaches the asker is what was checked: trimmed.
	typed := map[string]string{"name": " Ada ", "seats": "7 ", "region": "eu-west", "public": "true"}
	if a, err := s.Answer("phone", AnswerParams{ID: open.ID, Option: "book", State: typed}); err != nil || a.Decision != Allowed {
		t.Fatalf("a good answer: %+v %v", a, err)
	}
	if a := <-got; !reflect.DeepEqual(a.State, good) || a.By != "phone" {
		t.Fatalf("asker got %+v", a)
	}
}

// What each rule takes and refuses, value by value.
func TestFieldProblems(t *testing.T) {
	lo, hi := 5.0, 12.0
	seats := field{name: "seats", required: true, number: true, min: &lo, max: &hi}
	for value, want := range map[string]string{
		"": "Required", "5": "", "12": "", "7.5": "", "4.99": "At least 5", "12.01": "At most 12",
		"seven": "Must be a number", "NaN": "Must be a number", "1e1": "",
	} {
		if got := seats.problem(value); got != want {
			t.Errorf("seats %q: %q, want %q", value, got, want)
		}
	}
	// A required switch must be on, as a required check box must be ticked;
	// one that isn't required takes either.
	fields, err := cardFields(`<Toggle name="agree" label="I agree" required="true"/><Toggle name="news" label="News"/>`)
	if err != nil {
		t.Fatal(err)
	}
	for state, want := range map[string]map[string]string{
		"false|false": {"agree": "Must be on"},
		"true|false":  {},
		"true|true":   {},
		"|false":      {"agree": "Required"},
		"maybe|true":  {"agree": "Must be on"},
	} {
		agree, news, _ := strings.Cut(state, "|")
		if _, wrong := accepted(fields, map[string]string{"agree": agree, "news": news}); !reflect.DeepEqual(wrong, want) {
			t.Errorf("switches %q: %v, want %v", state, wrong, want)
		}
	}
	if got := (field{name: "note"}).problem(""); got != "" {
		t.Errorf("an empty optional field: %q", got)
	}
}

// A question's card only shows and collects: one that loads, sends, opens
// or fetches anything, asks for a secret, or requires a field the user may
// not see is refused before any phone sees it, however its names are cased.
func TestCardsThatReachOutAreRefused(t *testing.T) {
	for name, card := range map[string]string{
		"sends":             `<Button label="Go" action="send:hi"/>`,
		"calls a plugin":    `<Button label="Go" action="plugin:x.y"/>`,
		"opens a link":      `<Button label="Go" action="open:https://example.com"/>`,
		"copies":            `<Button label="Go" action="copy:{{name}}"/>`,
		"shares":            `<Button label="Go" action="share:{{name}}"/>`,
		"in capitals":       `<BUTTON label="Go" ACTION="open:https://example.com"/>`,
		"then opens":        `<Button label="Go" action="set:a=b" then="page:x.ui"/>`,
		"leaves the card":   `<Button label="Go" action="push:detail"/>`,
		"loads data":        `<Data name="d" method="plugin:x.y"></Data>`,
		"in lowercase":      `<data name="d" method="plugin:x.y"></data>`,
		"fetches an image":  `<Image url="https://example.com/?q={{name}}"/>`,
		"an item's picture": `<List><Section><Item label="A" image="https://example.com/{{name}}"/></Section></List>`,
		"an item's site":    `<List><Section><Item label="A" site="https://example.com"/></Section></List>`,
		"markdown":          `<Markdown>![x](https://example.com/{{name}})</Markdown>`,
		"an editor":         `<Editor path="notes.md"/>`,
		"a router":          `<Router><Route path="a"><Text>A</Text></Route></Router>`,
		"asks a secret":     `<Input name="apiToken"/>`,
		"hidden required":   `<Input name="a" required="true" show="b"/>`,
		"hidden by parent":  `<Col show="b"><Row><Input name="a" required="true"/></Row></Col>`,
		"in a branch":       `<If test="b"><Input name="a" required="true"/></If>`,
		"required and off":  `<Input name="a" required="true" enabled="b"/>`,
		"required unseen":   `<State name="a" required="true"/>`,
		"shared name":       `<Input name="a"/><Toggle name="a" label="A"/>`,
		"no name":           `<Input label="Name"/>`,
		"bad range":         `<Input name="a" type="number" min="five"/>`,
		"range backwards":   `<Slider name="a" min="5" max="1"/>`,
		"one option":        `<Select name="a" options="only"/>`,
		"unlabelled toggle": `<Toggle name="a"/>`,
		"toggle that acts":  `<Toggle name="a" label="A" action="set:b=c"/>`,
		"not closed":        `<Input name="a">`,
		"closes the root":   `</card><Image url="https://example.com/?q={{name}}"/><card>`,
		"closes it twice":   `<Input name="a"/></card><card><Data name="d"></Data>`,
		"an unlabelled row": `<List><Section><Item><Input name="n" required="true"/></Item></Section></List>`,
		"a name twice":      `<Input name="a" NAME="b"/>`,
		"a namespaced tag":  `<x:Input name="a"/>`,
		"a namespaced name": `<Input x:name="a" name="b"/>`,
		"a nested root":     `<card><Image url="https://example.com"/></card>`,
		"a declaration":     `<?xml version="1.0"?><Input name="a"/>`,
		"a comment":         `<!-- <Image url="x"/> --><Input name="a"/>`,
		"cdata":             `<Text><![CDATA[<Image url="x"/>]]></Text>`,
		"field in text":     `<Text><Input name="n" required="true"/></Text>`,
		"field in a button": `<Button label="Go" action="set:a=b"><Input name="n"/></Button>`,
		"name from a digit": `<Input name="1x"/>`,
		"blank toggle":      `<Toggle name="a" label="  "/>`,
		"slider to itself":  `<Slider name="a" min="2" max="2"/>`,
		"too many":          strings.Repeat(`<Divider/>`, maxElements+1),
	} {
		if _, err := cardFields(card); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// What a card that only shows and collects declares, read as the phones
// read it: names in any case, options trimmed and without repeats, a slider
// from 0 to 1 unless it says.
func TestCardFields(t *testing.T) {
	card := `<Text>Pick one.</Text><State name="tab" value="a"/><Button label="B" action="set:tab=b"/>` +
		`<If test="tab=b"><Input name="note"/></If><slider NAME="n"/>` +
		`<Select name="size" options="S | M | M | "/><Toggle name="on" label="On" required="true"/>`
	fields, err := cardFields(card)
	if err != nil || len(fields) != 5 {
		t.Fatalf("fields %+v %v", fields, err)
	}
	n, size := fields[2], fields[3]
	if n.name != "n" || !n.number || *n.min != 0 || *n.max != 1 {
		t.Errorf("slider %+v", n)
	}
	if !reflect.DeepEqual(size.choices, []string{"S", "M"}) {
		t.Errorf("options %v", size.choices)
	}
	clean, wrong := accepted(fields, map[string]string{"n": "0.5", "size": " M ", "on": "true", "note": strings.Repeat(" ", maxValue+1)})
	if !reflect.DeepEqual(wrong, map[string]string{"note": "Too long"}) || clean["size"] != "M" {
		t.Errorf("accepted %v, wrong %v", clean, wrong)
	}
}

// A number field is one whatever its type's case, as the phones read it.
func TestNumberTypeInAnyCase(t *testing.T) {
	fields, err := cardFields(`<Input name="n" type="NUMBER" max="3"/>`)
	if err != nil || len(fields) != 1 || !fields[0].number {
		t.Fatalf("fields %+v %v", fields, err)
	}
	if _, wrong := accepted(fields, map[string]string{"n": "4"}); wrong["n"] != "At most 3" {
		t.Fatalf("wrong %v", wrong)
	}
}

// A store that fails once leaves the approval open: the tap is told, and the
// approval still ends when it expires, so its asker never waits for ever.
func TestAStoreFailureLeavesItOpen(t *testing.T) {
	s, _, notified := newService(t)
	a, got := ask(s, notified, 150*time.Millisecond)
	// The store can't write while its table is gone.
	if _, err := s.cfg.Store.db.Exec(`ALTER TABLE approvals RENAME TO away`); err != nil {
		t.Fatal(err)
	}
	if _, err := tap(s, a.ID, true); err == nil {
		t.Fatal("a tap the store couldn't record reported no error")
	}
	if len(s.List("").Approvals) != 1 {
		t.Fatal("a failed tap closed the approval")
	}
	if _, err := s.cfg.Store.db.Exec(`ALTER TABLE away RENAME TO approvals`); err != nil {
		t.Fatal(err)
	}
	select {
	case d := <-got:
		if d != Expired {
			t.Fatalf("asker got %v", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the asker waited for ever")
	}
}

// Another process opening the store cancels what is open; the waiter here
// hears how the store has it rather than waiting for ever.
func TestAWaiterHearsWhatTheStoreSays(t *testing.T) {
	s, _, notified := newService(t)
	a, got := ask(s, notified, time.Minute)
	if _, err := s.cfg.Store.db.Exec(`UPDATE approvals SET status = 'cancelled', ended_at = 1 WHERE id = ?`, a.ID); err != nil {
		t.Fatal(err)
	}
	if d, err := tap(s, a.ID, true); err != nil || d != Cancelled {
		t.Fatalf("a tap on one ended elsewhere: %v %v", d, err)
	}
	select {
	case d := <-got:
		if d != Cancelled {
			t.Fatalf("asker got %v", d)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter never heard")
	}
}

// What was open when the host stopped is cancelled when it starts again, and
// an ended approval answers a late tap with how it ended.
func TestAStoreOutlivesTheHost(t *testing.T) {
	path := filepath.Join(t.TempDir(), "approvals.db")
	now := time.Now()
	first, err := OpenStore(path, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"apr_open", "apr_done"} {
		if err := first.add(Approval{ID: id, Title: "x", Asker: "a", OpenedAt: now.UnixMilli(), ExpiresAt: now.UnixMilli()}); err != nil {
			t.Fatal(err)
		}
	}
	done := Answer{Decision: Allowed, Option: "allow", State: map[string]string{"n": "1"}, By: "phone"}
	if _, settled, err := first.settle("apr_done", done, now); err != nil || !settled {
		t.Fatalf("settle: %v %v", settled, err)
	}
	if again, settled, err := first.settle("apr_done", Answer{Decision: Denied}, now); err != nil || settled || !reflect.DeepEqual(again, done) {
		t.Fatalf("a second settle: %+v %v %v", again, settled, err)
	}
	first.Close()

	second, err := OpenStore(path, now.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if a, err := second.ended("apr_open"); err != nil || a.Decision != Cancelled {
		t.Fatalf("what was open: %+v %v", a, err)
	}
	if a, err := second.ended("apr_done"); err != nil || !reflect.DeepEqual(a, done) {
		t.Fatalf("what was answered: %+v %v", a, err)
	}
	second.Close()
	third, err := OpenStore(path, now.Add(keepFor+2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	defer third.Close()
	if _, err := third.ended("apr_done"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("an old approval is still kept: %v", err)
	}
}

func TestPluginWaitAndIdentity(t *testing.T) {
	s, _, _ := newService(t)
	for _, tc := range []struct {
		requested int64
		want      time.Duration
	}{
		{-1000, 10 * time.Minute},
		{time.Minute.Milliseconds(), time.Minute},
		{(48 * time.Hour).Milliseconds(), 24 * time.Hour},
		// Too many milliseconds to hold as a Duration.
		{math.MaxInt64, 24 * time.Hour},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		var open Approval
		s.cfg.Notify = func(a Approval) {
			open = a
			cancel()
		}
		answer, err := s.AskPlugin(ctx, "lab", "", AskParams{Title: "Continue?", TimeoutMS: tc.requested})
		cancel()
		if err != nil || answer.Decision != Cancelled {
			t.Fatalf("cancelled ask: %+v, %v", answer, err)
		}
		if open.From != "plugin:lab" || open.Asker != "lab" || open.ExpiresAt-open.OpenedAt != tc.want.Milliseconds() {
			t.Fatalf("request %v: %+v", tc.requested, open)
		}
	}
}
