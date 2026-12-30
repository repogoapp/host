package claude

import (
	"context"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
)

func TestHandoffPromptHookOnce(t *testing.T) {
	r := directTestRunner(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req := agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: "handoff-check", Handoff: &agent.Handoff{Text: "private-note"}}
	io := agent.TurnIO{TurnID: "one", Emit: func(agent.Event) {}}
	res, err := r.Send(ctx, req, io)
	if err != nil || res.SessionID == "" {
		t.Fatalf("hook: %v", err)
	}
	raw := []byte(`{"type":"attachment","attachment":{"type":"hook_additional_context","content":["private-note"]}}`)
	if events, _ := new(Sessions).ParseLine(raw); len(events) != 0 {
		t.Fatal("injection in history")
	}
}
