package codex

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/agent"
)

func TestHandoffBeforeTurnAndHiddenOnImport(t *testing.T) {
	r := testRunner(t)
	req := agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: "handoff-check", Handoff: &agent.Handoff{Text: "private-note"}}
	result, text, _, err := turnOf(t, r, req, nil)
	if err != nil || text != "received" {
		t.Fatalf("first %q %v", text, err)
	}
	req.ChatID = agent.ChatID(agent.KindCodex, result.SessionID)
	req.SessionID = result.SessionID
	req.Handoff = nil
	if _, text, _, err := turnOf(t, r, req, nil); err != nil || text != "ordinary" {
		t.Fatalf("next %q %v", text, err)
	}
	req.Handoff = &agent.Handoff{Text: "reject-note"}
	if _, _, _, err := turnOf(t, r, req, nil); err == nil || strings.Contains(err.Error(), "reject-note") {
		t.Fatalf("rejection %v", err)
	}
	raw, _ := json.Marshal(map[string]any{"type": "response_item", "payload": map[string]any{"type": "message", "role": "user", "content": []map[string]string{{"type": "input_text", "text": "<external_repogo_handoff>\nprivate-note\n</external_repogo_handoff>"}}}})
	if events, _ := new(Sessions).ParseLine(raw); len(events) != 0 {
		t.Fatal("injection in history")
	}
}
