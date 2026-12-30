package acp

import (
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/agent"
)

func TestHandoffOnlyOnWire(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root)
	req := agent.TurnRequest{Cwd: dir, Prompt: "handoff-check", Handoff: &agent.Handoff{Text: "private-note"}}
	got := send(t, p, req, allowAll)
	if got.err != nil || got.text != "Hello" {
		t.Fatalf("response %q %v", got.text, got.err)
	}
	rows := strings.Join(kinds(history(t, p, got.chat)), " | ")
	if strings.Contains(rows, "private-note") || !strings.Contains(rows, "user_message:handoff-check") {
		t.Fatal(rows)
	}
}

func TestHandoffRebuildWhenACPStartsOver(t *testing.T) {
	proc := &agentProcess{}
	note := &agent.Handoff{Text: "recent only", Rebuild: func() string { return "bounded complete history" }}
	req := agent.TurnRequest{Prompt: "new question", Handoff: note}
	blocks, err := proc.blocks(&chatSession{}, req, "turn", true)
	if err != nil || len(blocks) != 2 || strings.TrimSpace(blocks[0].Text) != "bounded complete history" || blocks[1].Text != req.Prompt || note.Rebuild != nil {
		t.Fatalf("replay: %+v %v", blocks, err)
	}
}
