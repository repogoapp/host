package acp

import (
	"encoding/json"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/toollabel"
)

func TestToolRowIsTheAgentsTitleWithAKindForItsInput(t *testing.T) {
	p := &Provider{}
	for _, c := range []struct {
		title, input string
		kind         toollabel.Kind
	}{
		{"Search Tesla news", `{"query":"Tesla news"}`, toollabel.KindSearch},
		{"Run npm cache clean", `{"command":"npm cache clean --force"}`, toollabel.KindShell},
		{"Fetch the page", `{"url":"https://eve.dev"}`, toollabel.KindWeb},
		{"Roll dice", `{"count":2}`, toollabel.KindTool},
	} {
		row := p.ToolRow(agent.ToolCall{Name: c.title, Input: json.RawMessage(c.input)})
		if row.Name != c.title || row.Kind != c.kind || row.Labels == nil || row.Labels.Completed != c.title {
			t.Fatalf("%s: %+v %+v", c.title, row, row.Labels)
		}
	}
	if row := p.ToolRow(agent.ToolCall{}); row.Name != "" {
		t.Fatalf("unnamed call labeled: %+v", row)
	}
}
