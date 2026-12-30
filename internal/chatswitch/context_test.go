package chatswitch

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/redact"
)

func message(text string) agent.Event { return agent.Event{Kind: agent.EventUserMessage, Text: text} }

func TestHandoffRespectsVisitsAndCuts(t *testing.T) {
	a := []agent.Event{message("original"), message("external"), message("correction")}
	b := []agent.Event{message("middle"), message("unrelated")}
	one := 1
	ranges := []Range{
		{Session: "a", Agent: agent.KindClaude, Events: a, End: &one},
		{Session: "b", Agent: agent.KindCodex, Events: b, End: &one},
		{Session: "a", Agent: agent.KindClaude, Events: a, Start: 2},
	}
	for _, tc := range []struct {
		resume  string
		want    int
		earlier bool
	}{{"", 3, true}, {"b", 1, false}, {"fresh", 3, true}} {
		note, err := BuildContext(Input{Ranges: ranges, Resume: tc.resume})
		if err != nil || note.Included != tc.want || strings.Contains(note.Text, "external") || strings.Contains(note.Text, "unrelated") || !strings.Contains(note.Text, "correction") || strings.Contains(note.Text, "original") != tc.earlier {
			t.Fatalf("%s: %+v %v", tc.resume, note, err)
		}
	}
	ranges[0].Start = 3
	if _, err := BuildContext(Input{Ranges: ranges}); err != ErrRange {
		t.Fatal(err)
	}
}

func TestHandoffFiltersAndRedacts(t *testing.T) {
	v := redact.New()
	v.Add("private-canary")
	exit := 1
	events := []agent.Event{
		message("keep private-canary token=abcdef123456"),
		{Kind: agent.EventReasoning, Text: "HIDDEN"},
		{Kind: agent.EventThought, Text: "HIDDEN"},
		{Kind: agent.EventChatEvent, Text: "HIDDEN"},
		{Kind: agent.EventToolCall, Tool: &agent.ToolCall{CallID: "1", Name: "Bash", Input: json.RawMessage(`{"command":"go test ./... && echo HIDDEN"}`)}},
		{Kind: agent.EventToolResult, Tool: &agent.ToolCall{CallID: "1", Output: "HIDDEN", Result: &agent.ToolResult{ExitCode: &exit, Stderr: "HIDDEN"}}},
		{Kind: agent.EventToolCall, Tool: &agent.ToolCall{CallID: "2", Name: "Edit", Input: json.RawMessage(`{"file_path":"/HIDDEN/main.go","content":"HIDDEN"}`)}},
		{Kind: agent.EventToolResult, Tool: &agent.ToolCall{CallID: "2"}},
		{Kind: agent.EventTurnFailed, Error: "HIDDEN"},
		{Kind: agent.EventText, Text: "fix next"},
	}
	note, err := BuildContext(Input{Ranges: []Range{{Events: events, Agent: agent.KindCodex}}, Mask: v.Text})
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"private-canary", "abcdef123456", "HIDDEN"} {
		if strings.Contains(note.Text, text) {
			t.Fatal("private text escaped")
		}
	}
	for _, text := range []string{"[redacted]", "test command failed", "main.go", "fix next", "turn failed"} {
		if !strings.Contains(note.Text, text) {
			t.Errorf("missing %s", text)
		}
	}
	if empty, err := BuildContext(Input{Ranges: []Range{{Events: events[1:4]}}}); err != nil || empty.Text != "" {
		t.Fatal("injected empty note")
	}
}

func TestHandoffBudget(t *testing.T) {
	events := []agent.Event{message("Never deploy")}
	for i := 0; i < 50; i++ {
		events = append(events, agent.Event{Kind: agent.EventText, Text: strings.Repeat("🍎", 1500)})
	}
	events = append(events, message("Correction "+strings.Repeat("界", 4000)+" keep local"), agent.Event{Kind: agent.EventText, Text: "latest reply"})
	in := Input{Ranges: []Range{{Agent: agent.KindClaude, Events: events}}}
	n, err := BuildContext(in)
	if err != nil || !n.Truncated || len(n.Text) > MaxBytes || !utf8.ValidString(n.Text) || n.Included >= n.Available {
		t.Fatalf("length %d, %v", len(n.Text), err)
	}
	for _, word := range []string{"Never deploy", "Correction", "keep local", "latest reply"} {
		if !strings.Contains(n.Text, word) {
			t.Fatal(word)
		}
	}
	if again, _ := BuildContext(in); again != n {
		t.Fatal("non-deterministic")
	}
}

func TestHandoffPreservesLongSpecAndEarlyRestriction(t *testing.T) {
	spec := strings.Repeat("project details ", 570)
	events := []agent.Event{message(spec)}
	note, err := BuildContext(Input{Ranges: []Range{{Events: events}}})
	if err != nil || note.Truncated || !strings.Contains(note.Text, strings.TrimSpace(spec)) {
		t.Fatal("shortened spec with space available")
	}
	events = append(events, message("Don't commit any changes"))
	for range 200 {
		events = append(events, message(strings.Repeat("please continue ", 10)))
	}
	events = append(events, message("final correction"))
	note, err = BuildContext(Input{Ranges: []Range{{Events: events}}})
	if err != nil || !note.Truncated || !strings.Contains(note.Text, "Don't commit") || !strings.Contains(note.Text, "final correction") {
		t.Fatal("lost constraint or correction")
	}
}

func TestLookupPrompt(t *testing.T) {
	mask := redact.New()
	mask.Add("hidden-canary")
	n := 1
	input := Input{Resume: "a", Mask: mask.Text, Ranges: []Range{
		{Session: "a", Events: []agent.Event{message("already known")}, End: &n},
		{Session: "b", Events: []agent.Event{message("earlier"), message("latest hidden-canary"), {Kind: agent.EventText, Text: "reply " + strings.Repeat("界", 1200)}}},
	}}
	note, err := BuildContext(input)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`chats_events with {"mode":"outline","scope":"handoff"}`, "previous session", "latest", "reply", "[redacted]"} {
		if !strings.Contains(note.Lookup, want) {
			t.Fatalf("missing %q: %s", want, note.Lookup)
		}
	}
	if strings.Contains(note.Lookup, "already known") || strings.Contains(note.Lookup, "hidden-canary") || strings.Contains(note.Lookup, `user "earlier"`) || !utf8.ValidString(note.Lookup) || len(note.Lookup) > 2300 {
		t.Fatal(note.Lookup)
	}
	if !strings.Contains(note.Text, "earlier") || strings.Contains(note.Text, "chats_events") {
		t.Fatal("inline fallback changed")
	}
}
