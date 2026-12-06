package codex

import (
	"testing"

	"github.com/repogoapp/host/internal/agent"
)

// Codex 0.174 ends a failed turn with task_complete carrying the error, and
// writes no separate error line: the transcript must still show it failed.
func TestTaskCompleteWithErrorFails(t *testing.T) {
	c := &Sessions{}
	cases := []struct {
		line string
		kind agent.EventKind
		err  string
	}{
		{`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"t1","last_agent_message":null,"error":{"message":"workspace routing discovery unauthorized (401)","codex_error_info":"other"}}}`,
			agent.EventTurnFailed, "workspace routing discovery unauthorized (401)"},
		{`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"t1","error":null}}`, agent.EventTurnFinished, ""},
		{`{"type":"event_msg","payload":{"type":"task_complete","turn_id":"t1"}}`, agent.EventTurnFinished, ""},
	}
	for _, tc := range cases {
		got, _ := c.ParseLine([]byte(tc.line))
		if len(got) != 1 || got[0].Kind != tc.kind || got[0].Error != tc.err || got[0].TurnID != "t1" {
			t.Errorf("%s\n got %+v, want %s %q", tc.line, got, tc.kind, tc.err)
		}
	}
}
