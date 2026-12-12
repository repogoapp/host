package codex

import (
	"testing"

	"github.com/repogoapp/host/internal/agent"
)

// A turn Codex starts itself to pursue the thread's goal begins its own reply,
// as a typed prompt's does; one a person prompted doesn't get the marker.
func TestGoalTurnStartsItsOwnReply(t *testing.T) {
	lines := []string{
		`{"timestamp":"2026-12-12T10:00:00.000Z","type":"event_msg","payload":{"type":"task_started","turn_attribution":{"turn_id":"t1","turn_trigger":null},"turn_id":"t1"}}`,
		`{"timestamp":"2026-12-12T10:00:01.000Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"Build it"}]}}`,
		`{"timestamp":"2026-12-12T10:00:02.000Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t1"}}`,
		`{"timestamp":"2026-12-12T10:00:03.000Z","type":"event_msg","payload":{"type":"task_started","turn_attribution":{"turn_id":"t2","turn_trigger":"goal"},"turn_id":"t2"}}`,
		`{"timestamp":"2026-12-12T10:00:03.000Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<codex_internal_context source=\"goal\">\nContinue working toward the active thread goal.</codex_internal_context>"}]}}`,
		`{"timestamp":"2026-12-12T10:00:04.000Z","type":"event_msg","payload":{"type":"task_complete","turn_id":"t2"}}`,
	}
	c := &Sessions{}
	var events []agent.Event
	for _, line := range lines {
		got, _ := c.ParseLine([]byte(line))
		events = append(events, got...)
	}
	events = c.Normalize(events)

	var kinds []agent.EventKind
	for _, e := range events {
		kinds = append(kinds, e.Kind)
		if e.Kind == agent.EventAgentTurn && (e.Text != "goal" || e.TurnID != "t2") {
			t.Fatalf("agent turn = %+v, want goal on t2", e)
		}
	}
	want := []agent.EventKind{
		agent.EventTurnStarted, agent.EventUserMessage, agent.EventTurnFinished,
		agent.EventTurnStarted, agent.EventAgentTurn, agent.EventTurnFinished,
	}
	if len(kinds) != len(want) {
		t.Fatalf("kinds = %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("kinds = %v, want %v", kinds, want)
		}
	}
}
