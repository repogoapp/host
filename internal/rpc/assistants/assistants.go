// Package assistants is the `assistants.*` methods: the voice assistants on
// this Mac, such as Skydive; the driving lives in internal/assistants.
package assistants

import (
	"context"

	"github.com/repogoapp/host/internal/assistants"
	"github.com/repogoapp/host/internal/rpc"
)

type Deps struct {
	Assistants *assistants.Service
}

type ListResult struct {
	Assistants []assistants.Assistant `json:"assistants" wire:"array"`
}

type GetParams struct {
	ID string `json:"id"`
}

type StartParams struct {
	ID string `json:"id"`
}

type StopParams struct {
	ID string `json:"id"`
}

type MuteParams struct {
	ID    string `json:"id"`
	Muted bool   `json:"muted"`
}

func Register(r *rpc.Router, d Deps) {
	rpc.Add(r, "assistants.list", d.list, rpc.MCP, rpc.Tool("The voice assistants on this Mac, such as Skydive, "+
		"and what each is doing: not_installed, not_running, unavailable (with the problem), closed, open, "+
		"muted or listening."), rpc.Read, rpc.LiveOn("assistants.changed"))
	rpc.Add(r, "assistants.get", d.get, rpc.MCP, rpc.Tool("What one voice assistant is doing, by its id "+
		"from assistants.list."), rpc.Read, rpc.LiveOn("assistants.changed"))
	// The changes finish if the caller leaves: a stop cut short leaves Skydive's
	// composer up. An agent asks before a session can hear the mic; stopping
	// only takes it off, so it doesn't.
	rpc.Add(r, "assistants.start", d.start, rpc.Detached, rpc.MCP, rpc.Asks("Start {{id}} listening on the Mac?"),
		rpc.Tool("Start a voice assistant listening, by its id; waits until it is. It must be running: "+
			"Skydive is opened from ChatGPT. Asks the user first."), rpc.Write)
	rpc.Add(r, "assistants.stop", d.stop, rpc.Detached, rpc.MCP, rpc.Tool("End a voice assistant's session "+
		"and hide it, by its id; it keeps running for the next start."), rpc.Write)
	rpc.Add(r, "assistants.mute", d.mute, rpc.Detached, rpc.MCP, rpc.Asks("Change {{id}}'s mic on the Mac?"),
		rpc.Tool("Turn a voice assistant's mic off (muted true) or back on during its session, by its id. "+
			"Asks the user first."), rpc.Write)
}

func (d Deps) list(ctx context.Context, _ rpc.Caller, _ rpc.None) (ListResult, error) {
	return ListResult{Assistants: d.Assistants.List(ctx)}, nil
}

func (d Deps) get(ctx context.Context, _ rpc.Caller, p GetParams) (assistants.Assistant, error) {
	return d.Assistants.Get(ctx, p.ID)
}

func (d Deps) start(ctx context.Context, _ rpc.Caller, p StartParams) (assistants.Assistant, error) {
	return d.Assistants.Start(ctx, p.ID)
}

func (d Deps) stop(ctx context.Context, _ rpc.Caller, p StopParams) (assistants.Assistant, error) {
	return d.Assistants.Stop(ctx, p.ID)
}

func (d Deps) mute(ctx context.Context, _ rpc.Caller, p MuteParams) (assistants.Assistant, error) {
	return d.Assistants.Mute(ctx, p.ID, p.Muted)
}
