// Package apps is the `apps.*` methods: the apps built and run on this
// machine, where they're installed and how they got there.
package apps

import (
	"context"

	"github.com/repogoapp/host/internal/actions"
	core "github.com/repogoapp/host/internal/apps"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/screens"
)

type Deps struct {
	Apps *core.Service
}

type ListParams struct {
	// Path is a project whose own apps are wanted too, on a screen or not.
	Path string `json:"path,omitempty"`
}

type IconParams struct {
	Platform screens.Platform `json:"platform"`
	ID       string           `json:"id"`
}

type OpenParams struct {
	ScreenID string `json:"screen_id"`
	AppID    string `json:"app_id"`
}

type RunParams struct {
	Path     string `json:"path" doc:"The project's folder"`
	ScreenID string `json:"screen_id" doc:"The simulator or emulator, as screens.list gives it, or the phone, as apps.list does"`
	AppID    string `json:"app_id"`
	// Configuration is one of the project's; empty is the installed build's, else the project's default.
	Configuration string `json:"configuration,omitempty"`
}

type RunResult struct {
	Run actions.Run `json:"run"`
}

func Register(r *rpc.Router, d Deps) {
	// list answers everything at once and sends the caller each later change as
	// apps.changed, wherever it was made, until it unwatches or disconnects.
	rpc.Add(r, "apps.list", d.list)
	// unwatch stops those changes. With nobody watching, the host reads nothing.
	rpc.Add(r, "apps.unwatch", d.unwatch)
	// icon is read again only when an app's icon in the list differs.
	rpc.Add(r, "apps.icon", d.icon)
	// open starts the simulator when it's off, and answers once the app is
	// open. It never builds, so what opens may be stale.
	rpc.Add(r, "apps.open", d.open, rpc.Detached)
	// run builds one of the project's apps, installs it on a simulator or
	// emulator, starting one that's off, or a phone, and opens it. It answers
	// once started: apps.changed follows the build, whose id is the run's.
	rpc.Add(r, "apps.run", d.run)
}

func (d Deps) list(ctx context.Context, c rpc.Caller, a ListParams) (core.Snapshot, error) {
	return d.Apps.List(ctx, c.Device, a.Path)
}

func (d Deps) unwatch(_ context.Context, c rpc.Caller, _ rpc.None) (rpc.Ack, error) {
	d.Apps.Unwatch(c.Device)
	return rpc.OK, nil
}

func (d Deps) icon(_ context.Context, _ rpc.Caller, a IconParams) (core.Icon, error) {
	return d.Apps.Icon(a.Platform, a.ID)
}

func (d Deps) open(ctx context.Context, _ rpc.Caller, a OpenParams) (rpc.Ack, error) {
	return rpc.OK, d.Apps.Open(ctx, a.ScreenID, a.AppID)
}

func (d Deps) run(ctx context.Context, c rpc.Caller, a RunParams) (RunResult, error) {
	run, err := d.Apps.Run(ctx, c.Device, a.Path, a.ScreenID, a.AppID, a.Configuration)
	return RunResult{Run: run}, err
}
