// Package agents is the `agents.*` methods: every agent a chat in a project
// can start with, for the agent picker. The environment's run through
// internal/agents; a project's own through internal/agents/acp.
package agents

import (
	"context"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agentcatalog"
	"github.com/repogoapp/host/internal/rpc"
)

type Deps struct {
	// Environment is the agents this host installs and signs in.
	Environment agent.Providers
	// Catalog is what each environment agent's CLI last said it offers.
	Catalog interface {
		Last(kind agent.Kind) (agentcatalog.Catalog, bool)
	}
}

type ListParams struct {
	// Project is ignored: every project offers the same agents. Hosts before 0.1.59
	// require it, so apps and agents still send it to an environment that
	// may be older; drop the field once those are gone.
	Project string `json:"project,omitempty" doc:"A project's folder. Ignored here, the list is the same for every project, but send one when calling another environment, which may run an older host that requires it"`
}

type ListResult struct {
	Agents []AgentChoice `json:"agents" wire:"array"`
}

// AgentChoice is one agent the picker offers, as chats.start takes it: Model
// is the default of Models; Modes and PermissionModes are the values its
// config's mode and permission_mode accept.
type AgentChoice struct {
	Agent           string       `json:"agent"`
	Name            string       `json:"name"`
	Models          []AgentModel `json:"models,omitempty"`
	Model           string       `json:"model,omitempty"`
	Modes           []string     `json:"modes,omitempty"`
	PermissionModes []string     `json:"permission_modes,omitempty"`
}

// AgentModel is one model: ID as chats.start's config takes it, and the
// efforts its reasoning_level accepts, DefaultEffort when none is set.
type AgentModel struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Efforts       []string `json:"efforts,omitempty"`
	DefaultEffort string   `json:"default_effort,omitempty"`
}

func Register(r *rpc.Router, d Deps) {
	rpc.Add(r, "agents.list", d.list, rpc.MCP, rpc.Tool("The agents a chat can start with, "+
		"for chats.start: each one's models, default model, the efforts (reasoning_level) each "+
		"model accepts, and its modes and permission modes. The same in every project; pass a "+
		"project folder anyway when calling another environment, whose host may be older."), rpc.Read)
}

// list is the environment's agents, in the host's order. An agent's options
// are its cached catalog, so listing never waits on a CLI; one not read yet
// has none. The list is the same for every project, so p.Project isn't read.
func (d Deps) list(_ context.Context, _ rpc.Caller, _ ListParams) (ListResult, error) {
	out := make([]AgentChoice, 0, len(d.Environment))
	for _, a := range d.Environment {
		choice := AgentChoice{Agent: string(a.Kind()), Name: a.Tool.Name}
		if catalog, ok := d.Catalog.Last(a.Kind()); ok {
			choice.Models = catalogModels(catalog.Models)
			choice.Model = catalog.DefaultModel
			choice.Modes, choice.PermissionModes = turnModes, turnPermissions
		}
		out = append(out, choice)
	}
	return ListResult{Agents: out}, nil
}

// What chats.start's config takes for an environment agent: RepoGo's names,
// which each adapter maps onto its CLI's own, not the CLI's.
var (
	turnModes       = []string{"agent", "plan"}
	turnPermissions = []string{
		string(agent.PermissionApprovalRequired), string(agent.PermissionAutoAcceptEdits), string(agent.PermissionFullAccess),
	}
)

// catalogModels is the models the CLI's own picker offers, hidden ones left out.
func catalogModels(models []agentcatalog.Model) []AgentModel {
	var out []AgentModel
	for _, m := range models {
		if m.Hidden {
			continue
		}
		out = append(out, AgentModel{ID: m.ID, Name: m.Name, Efforts: m.Efforts, DefaultEffort: m.DefaultEffort})
	}
	return out
}
