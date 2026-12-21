// Package schedules is the `schedules.*` methods: the prompts this host runs
// on its own at a set time; the running lives in internal/schedule.
package schedules

import (
	"context"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chat"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/schedule"
	"github.com/repogoapp/host/internal/store"
)

type Deps struct {
	Schedules *schedule.Scheduler
}

type DeleteParams struct {
	ID string `json:"id"`
}

func Register(r *rpc.Router, d Deps) {
	rpc.Add(r, "schedules.list", d.list, rpc.MCP, rpc.Tool("The scheduled prompts on this environment, with "+
		"each one's project, agent and next run."), rpc.Read, rpc.LiveOn("schedules.changed"))
	rpc.Add(r, "schedules.save", d.save, rpc.MCP, rpc.NotFromChild, rpc.NotFromApp, rpc.NotRemote, rpc.Tool("Create a "+
		"scheduled prompt, or replace one by its id (blank id creates). It starts a new chat with prompt in the "+
		"project at path, with agent (as agents_list names it) and config, at minute past the hour (hourly), at "+
		"hour:minute (daily), or on weekday (1 = Sunday … 7) at hour:minute (weekly), in timezone (IANA, such as "+
		"America/New_York). Send every field: weekday 1 to 7 even when unused, enabled true to run it. Saved by "+
		"an agent, its permissions are no broader than the calling chat's."), rpc.Write)
	rpc.Add(r, "schedules.delete", d.delete, rpc.MCP, rpc.Tool("Delete a scheduled prompt by its id; "+
		"a run it already started goes on as a chat."), rpc.Write)
}

func (d Deps) list(context.Context, rpc.Caller, rpc.None) (schedule.Changed, error) {
	return d.Schedules.List()
}

// save keeps a schedule an agent saves within the agent's own permissions,
// as chats.start does, since each run starts a chat with its config.
func (d Deps) save(_ context.Context, c rpc.Caller, a store.Schedule) (schedule.Schedule, error) {
	if c.Agent != nil {
		caller := agent.TurnConfig{PermissionMode: agent.PermissionMode(c.Agent.PermissionMode), Mode: c.Agent.Mode}
		if err := chat.CapConfig(&a.Config, caller); err != nil {
			return schedule.Schedule{}, err
		}
	}
	return d.Schedules.Save(a)
}

func (d Deps) delete(_ context.Context, _ rpc.Caller, a DeleteParams) (rpc.Ack, error) {
	return rpc.OK, d.Schedules.Delete(a.ID)
}
