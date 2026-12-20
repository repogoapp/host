package agents

import (
	"reflect"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agentcatalog"
	"github.com/repogoapp/host/internal/clitool"
	"github.com/repogoapp/host/internal/rpc"
)

type catalogs map[agent.Kind]agentcatalog.Catalog

func (c catalogs) Last(kind agent.Kind) (agentcatalog.Catalog, bool) {
	catalog, ok := c[kind]
	return catalog, ok
}

// The picker gets one list: the environment's agents, each in the shape
// chats.start takes. An agent's options are its cached catalog's; one not read
// yet lists none. It's the same with no project and with the one a shipped
// app still sends.
func TestListIsTheEnvironmentsAgents(t *testing.T) {
	d := Deps{
		Environment: agent.Providers{
			{Tool: clitool.Tool{Kind: "claude", Name: "Claude"}},
			{Tool: clitool.Tool{Kind: "codex", Name: "Codex"}},
		},
		Catalog: catalogs{"claude": {
			Models: []agentcatalog.Model{
				{ID: "opus", Name: "Opus", Efforts: []string{"high", "max"}, DefaultEffort: "high"},
				{ID: "old", Name: "Old", Hidden: true},
			},
			DefaultModel: "opus",
		}},
	}
	got, err := d.list(t.Context(), rpc.Caller{}, ListParams{})
	if err != nil {
		t.Fatal(err)
	}
	old, err := d.list(t.Context(), rpc.Caller{}, ListParams{Project: "/not/a/root"})
	if err != nil || !reflect.DeepEqual(old, got) {
		t.Fatalf("a project changes the list: %+v, %v", old.Agents, err)
	}
	want := []AgentChoice{
		{Agent: "claude", Name: "Claude",
			Models: []AgentModel{{ID: "opus", Name: "Opus", Efforts: []string{"high", "max"}, DefaultEffort: "high"}},
			Model:  "opus", Modes: []string{"agent", "plan"},
			PermissionModes: []string{"approval-required", "auto-accept-edits", "full-access"}},
		{Agent: "codex", Name: "Codex"},
	}
	if !reflect.DeepEqual(got.Agents, want) {
		t.Fatalf("got %+v", got.Agents)
	}
}
