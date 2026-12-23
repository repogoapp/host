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

type ListenParams struct {
	ID string `json:"id"`
	On bool   `json:"on"`
}

type StopParams struct {
	ID string `json:"id"`
	// Left is the caller leaving the Mac (closing Remote Desktop): the voice
	// then goes off, the assistant staying open, and the device that started
	// it is told, as an alert or a push.
	Left bool `json:"left,omitempty"`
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
		rpc.Tool("Start a voice assistant listening, by its id; waits until it is. A Skydive that isn't "+
			"running is opened from ChatGPT first, which comes to the front. Asks the user first."), rpc.Write)
	// Mute and Pause Voice, from a phone: off, the session goes on without hearing.
	// No Tool: an agent turns hearing on only through start, which asks.
	rpc.Add(r, "assistants.listen", d.listen, rpc.Detached)
	rpc.Add(r, "assistants.stop", d.stop, rpc.Detached, rpc.MCP, rpc.Tool("End a voice assistant's session "+
		"and hide it, by its id; it keeps running for the next start."), rpc.Write)
}

func (d Deps) list(ctx context.Context, _ rpc.Caller, _ rpc.None) (ListResult, error) {
	return ListResult{Assistants: d.Assistants.List(ctx)}, nil
}

func (d Deps) get(ctx context.Context, _ rpc.Caller, p GetParams) (assistants.Assistant, error) {
	return d.Assistants.Get(ctx, p.ID)
}

func (d Deps) start(ctx context.Context, caller rpc.Caller, p StartParams) (assistants.Assistant, error) {
	// A device's own start, not an agent's or a plugin's through it, can be
	// that device's session (assistants.Service.Start).
	device := ""
	if caller.Agent == nil && caller.Plugin == "" {
		device = string(caller.Device)
	}
	return d.Assistants.Start(ctx, p.ID, device)
}

func (d Deps) listen(ctx context.Context, _ rpc.Caller, p ListenParams) (assistants.Assistant, error) {
	return d.Assistants.Listen(ctx, p.ID, p.On)
}

func (d Deps) stop(ctx context.Context, caller rpc.Caller, p StopParams) (assistants.Assistant, error) {
	leaving := ""
	if p.Left && caller.Agent == nil && caller.Plugin == "" {
		leaving = string(caller.Device)
	}
	return d.Assistants.Stop(ctx, p.ID, leaving)
}
