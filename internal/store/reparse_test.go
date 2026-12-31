package store

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/session"
)

// agentFile is a session file that only grows, read by parse.
type agentFile struct {
	id    ChatID
	lines []agent.Event
	parse func(agent.Event) []agent.Event
}

func (f *agentFile) say(at int64, text string) {
	call := fmt.Sprint("call", at)
	f.lines = append(f.lines, agent.Event{Kind: agent.EventUserMessage, At: at, Text: text},
		agent.Event{Kind: agent.EventToolCall, At: at + 1, Tool: &agent.ToolCall{CallID: call, Name: "Bash"}},
		agent.Event{Kind: agent.EventToolResult, At: at + 2, Tool: &agent.ToolCall{CallID: call, Output: "out"}},
		agent.Event{Kind: agent.EventText, At: at + 3, Text: "reply to " + text})
}

func (f *agentFile) entry() Entry {
	at := func(size int64) ([]agent.Event, error) {
		var out []agent.Event
		for _, line := range f.lines[:size] {
			out = append(out, f.parse(line)...)
		}
		return out, nil
	}
	n := int64(len(f.lines))
	events, _ := at(n)
	var updated int64
	if n > 0 {
		updated = f.lines[n-1].At
	}
	return Entry{Meta: session.Meta{Agent: f.id.Kind(), ID: f.id.SessionID(), Cwd: "/w", SizeBytes: n, UpdatedAt: time.UnixMilli(updated)}, Events: events, At: at}
}

func (f *agentFile) rowsBefore(at int64) (n int) {
	for _, line := range f.lines {
		if line.At < at {
			n += len(f.parse(line))
		}
	}
	return n
}

func asWritten(e agent.Event) []agent.Event { return []agent.Event{e} }

// parsers are ways a newer host can read the same lines.
var parsers = map[string]func(agent.Event) []agent.Event{
	"a row after the last": func(e agent.Event) []agent.Event {
		if e.Kind == agent.EventText {
			return []agent.Event{e, {Kind: agent.EventTurnFinished, At: e.At}}
		}
		return []agent.Event{e}
	},
	"more tool detail": func(e agent.Event) []agent.Event {
		if e.Kind == agent.EventToolResult {
			tool := *e.Tool
			tool.Result = &agent.ToolResult{DurationMS: 5}
			e.Tool = &tool
		}
		return []agent.Event{e}
	},
	"other text": func(e agent.Event) []agent.Event {
		e.Text = strings.TrimPrefix(e.Text, "reply to ")
		return []agent.Event{e}
	},
	"fewer rows": func(e agent.Event) []agent.Event {
		if e.Kind == agent.EventToolCall {
			return nil
		}
		return []agent.Event{e}
	},
	"more rows": func(e agent.Event) []agent.Event {
		if e.Kind == agent.EventText {
			return []agent.Event{{Kind: agent.EventReasoning, At: e.At, Text: "thinking"}, e}
		}
		return []agent.Event{e}
	},
}

// reads is a chat as its messages and dividers, a visit to each part.
func reads(t *testing.T, db *Store, id ChatID) string {
	t.Helper()
	page, err := db.Messages(id, 0, 500)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range page.Events {
		event, err := m.chatEvent()
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case event == ChatEventSwitch:
			out = append(out, "|")
		case event == ChatEventMissing:
			out = append(out, "?")
		case m.Kind == string(agent.EventUserMessage):
			out = append(out, m.Text)
		}
	}
	return strings.Join(out, " ")
}

// A host that reads the agents' files another way than the one that saved a
// switched chat's ranges still shows the chat, takes new replies, and can
// hand it on, with its cache or rebuilt.
func TestSwitchedChatOutlivesAParserChange(t *testing.T) {
	for name, parse := range parsers {
		for _, rebuilt := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, rebuilt %v", name, rebuilt), func(t *testing.T) {
				dir := t.TempDir()
				db, err := Open(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { db.Close() }()
				a, b := &agentFile{id: original, parse: asWritten}, &agentFile{id: second, parse: asWritten}
				src := func() map[ChatID]Entry { return map[ChatID]Entry{original: a.entry(), second: b.entry()} }
				hand := func(position int, from, to ChatID, at int64) error {
					attempt := SwitchAttempt{Key: SwitchKey{Scope: "device:phone", Key: fmt.Sprint(at), Hash: []byte("h")}, TurnID: fmt.Sprint(at), Resume: position > 0}
					id, err := db.ResolveChatID(original)
					if err != nil {
						return err
					}
					return db.CommitSwitch(id, chatswitch.Head{Agent: from.Kind(), Position: position}, to, time.UnixMilli(at), src(), &attempt)
				}
				a.say(100, "one")
				if err := db.SyncBatch([]Entry{a.entry()}); err != nil {
					t.Fatal(err)
				}
				id := assignedID(t, db, original)
				if err := hand(0, original, second, 200); err != nil {
					t.Fatal(err)
				}
				b.say(300, "two")
				if err := db.SyncJoined(id, 1, src()); err != nil {
					t.Fatal(err)
				}
				if err := hand(1, second, original, 400); err != nil {
					t.Fatal(err)
				}
				a.say(500, "three")
				if err := db.SyncJoined(id, 2, src()); err != nil {
					t.Fatal(err)
				}
				// Codex's session goes on in a terminal, outside the chat.
				b.say(550, "elsewhere")

				a.parse, b.parse = parse, parse
				if rebuilt {
					db = rebuildCache(t, db, dir)
				}
				a.say(600, "four")
				if err := db.SyncJoined(id, 2, src()); err != nil {
					t.Fatal(err)
				}
				if got := reads(t, db, original); got != "one | two | three four" {
					t.Fatalf("after the change: %s", got)
				}
				ranges, err := db.ChatSessions(id)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := VisitEvents(ranges, src()); err != nil {
					t.Fatalf("a handoff can't read it: %v", err)
				}
				// Whole, so the agent can go on in it and a delete takes its file.
				if end := *ranges[0].EndIndex; end != a.rowsBefore(200) {
					t.Fatalf("the first visit ends at %d, want %d", end, a.rowsBefore(200))
				}
				// Codex's session was carried on elsewhere, so it starts a new one.
				fresh := &agentFile{id: "codex:new", parse: parse}
				all := src()
				all[fresh.id] = fresh.entry()
				if err := db.CommitSwitch(id, chatswitch.Head{Agent: original.Kind(), Position: 2}, fresh.id, time.UnixMilli(700), all, nil); err != nil {
					t.Fatalf("handing it on: %v", err)
				}
				fresh.say(800, "five")
				all[fresh.id] = fresh.entry()
				if err := db.SyncJoined(id, 3, all); err != nil {
					t.Fatal(err)
				}
				if got := reads(t, db, original); got != "one | two | three four | five" {
					t.Fatalf("after handing it on: %s", got)
				}
			})
		}
	}
}

// A fork whose copied session opens with an earlier visit, which its history
// file already has, still leaves that part out after a parser change.
func TestForkOutlivesAParserChange(t *testing.T) {
	for name, parse := range parsers {
		for _, rebuilt := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, rebuilt %v", name, rebuilt), func(t *testing.T) {
				dir := t.TempDir()
				db, err := Open(dir)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { db.Close() }()
				a, b := &agentFile{id: original, parse: asWritten}, &agentFile{id: second, parse: asWritten}
				src := func() map[ChatID]Entry { return map[ChatID]Entry{original: a.entry(), second: b.entry()} }
				a.say(100, "one")
				if err := db.SyncBatch([]Entry{a.entry()}); err != nil {
					t.Fatal(err)
				}
				id := assignedID(t, db, original)
				if err := db.CommitSwitch(id, chatswitch.Head{Agent: original.Kind()}, second, time.UnixMilli(200), src(), nil); err != nil {
					t.Fatal(err)
				}
				b.say(300, "two")
				if err := db.SyncJoined(id, 1, src()); err != nil {
					t.Fatal(err)
				}
				back := SwitchAttempt{Key: SwitchKey{Scope: "device:phone", Key: "back", Hash: []byte("back")}, TurnID: "back", Resume: true}
				if err := db.CommitSwitch(id, chatswitch.Head{Agent: second.Kind(), Position: 1}, original, time.UnixMilli(400), src(), &back); err != nil {
					t.Fatal(err)
				}
				a.say(500, "three")
				if err := db.SyncJoined(id, 2, src()); err != nil {
					t.Fatal(err)
				}
				point, err := db.ForkPoint(id, "")
				if err != nil {
					t.Fatal(err)
				}
				h, err := db.EarlierHistory(id, point)
				if err != nil {
					t.Fatal(err)
				}
				copied := &agentFile{id: "claude:copy", lines: slices.Clone(a.lines), parse: asWritten}
				if err := db.SaveFork(copied.entry(), a.entry().Events, h); err != nil {
					t.Fatal(err)
				}
				if err := db.SyncBatch([]Entry{copied.entry()}); err != nil {
					t.Fatal(err)
				}

				copied.parse = parse
				if rebuilt {
					db = rebuildCache(t, db, dir)
				}
				copied.say(600, "four")
				for range 2 {
					if err := db.SyncBatch([]Entry{copied.entry()}); err != nil {
						t.Fatal(err)
					}
					if got := reads(t, db, copied.id); got != "one | two | three four" {
						t.Fatalf("after the change: %s", got)
					}
				}
			})
		}
	}
}

// A finished visit its file no longer has stays as the chat shows it. With
// nothing saved either, a missing-history line stands in for it.
func TestSwitchedChatKeepsAVisitItsFileLost(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { db.Close() }()
	a, b := &agentFile{id: original, parse: asWritten}, &agentFile{id: second, parse: asWritten}
	src := func() map[ChatID]Entry { return map[ChatID]Entry{original: a.entry(), second: b.entry()} }
	a.say(100, "one")
	if err := db.SyncBatch([]Entry{a.entry()}); err != nil {
		t.Fatal(err)
	}
	id := assignedID(t, db, original)
	if err := db.CommitSwitch(id, chatswitch.Head{Agent: original.Kind()}, second, time.UnixMilli(200), src(), nil); err != nil {
		t.Fatal(err)
	}
	b.say(300, "two")
	if err := db.SyncJoined(id, 1, src()); err != nil {
		t.Fatal(err)
	}
	a.lines = a.lines[:1]
	a.lines[0].Text = "rewritten"
	b.say(400, "three")
	if err := db.SyncJoined(id, 1, src()); err != nil {
		t.Fatal(err)
	}
	if got := reads(t, db, original); got != "one | two three" {
		t.Fatalf("with its cache: %s", got)
	}
	db = rebuildCache(t, db, dir)
	if err := db.SyncJoined(id, 1, src()); err != nil {
		t.Fatal(err)
	}
	if got := reads(t, db, original); got != "? | two three" {
		t.Fatalf("rebuilt: %s", got)
	}
}

// A chat last read before a parser change can be handed to another agent
// without a new message first; one whose file has grown since still can't.
func TestSwitchAfterAParserChange(t *testing.T) {
	for name, parse := range parsers {
		t.Run(name, func(t *testing.T) {
			db := newStore(t)
			a := &agentFile{id: original, parse: asWritten}
			a.say(100, "one")
			if err := db.SyncBatch([]Entry{a.entry()}); err != nil {
				t.Fatal(err)
			}
			id := assignedID(t, db, original)
			commit := func() error {
				return db.CommitSwitch(id, chatswitch.Head{Agent: original.Kind()}, second, time.UnixMilli(900),
					map[ChatID]Entry{original: a.entry(), second: (&agentFile{id: second, parse: parse}).entry()}, nil)
			}
			a.parse = parse
			lines := slices.Clone(a.lines)
			a.say(500, "unseen")
			if err := commit(); !errors.Is(err, ErrBoundary) {
				t.Fatalf("switched past a message the chat hasn't shown: %v", err)
			}
			a.lines = lines
			if err := commit(); err != nil {
				t.Fatal(err)
			}
			if got := reads(t, db, original); got != "one |" {
				t.Fatal(got)
			}
		})
	}
}
