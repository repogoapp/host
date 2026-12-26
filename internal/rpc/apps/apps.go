// Package apps is the `apps.*` methods: the apps built and run on this
// machine, where they're installed and how they got there.
package apps

import (
	"context"

	core "github.com/repogoapp/host/internal/apps"
	"github.com/repogoapp/host/internal/rpc"
)

type Deps struct {
	Apps *core.Service
}

func Register(r *rpc.Router, d Deps) {
	// list answers everything at once and sends the caller each later change as
	// apps.changed, wherever it was made, until it unwatches or disconnects. A
	// plugin has nowhere to hear them, so it only gets the answer.
	rpc.Add(r, "apps.list", d.list, rpc.Tool("The iOS and Android apps built and run on this environment, path's own "+
		"included: what builds each, the simulators, emulators and phones it's on, and the builds apps.run started. "+
		"Phones are as last checked, and each call checks them again for the next."), rpc.Read)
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
	rpc.Add(r, "apps.run", d.run, rpc.Tool("Build one of a project's apps, install it on a simulator, an emulator or "+
		"a phone this environment can reach, and open it. It answers once started: apps.list has the build, by the "+
		"run's id, and actions.output its log."), rpc.Write)
	// package only makes the file: getting it to a phone is the caller's.
	rpc.Add(r, "apps.package", d.pack, rpc.Tool("Build one of a project's apps into a signed .ipa or an .apk a phone "+
		"anywhere can install. It answers once started, with where the file will be: it's there when the run, in "+
		"actions.list, has exited with 0, and is kept a day. An .apk has Gradle's output-metadata.json beside it."), rpc.Write)
}

func (d Deps) list(ctx context.Context, c rpc.Caller, a core.ListParams) (core.Snapshot, error) {
	watcher := c.Device
	if c.Plugin != "" {
		watcher = ""
	}
	return d.Apps.List(ctx, watcher, a)
}

func (d Deps) unwatch(_ context.Context, c rpc.Caller, _ rpc.None) (rpc.Ack, error) {
	d.Apps.Unwatch(c.Device)
	return rpc.OK, nil
}

func (d Deps) icon(_ context.Context, _ rpc.Caller, a core.IconParams) (core.Icon, error) {
	return d.Apps.Icon(a)
}

func (d Deps) open(ctx context.Context, _ rpc.Caller, a core.OpenParams) (rpc.Ack, error) {
	return rpc.OK, d.Apps.Open(ctx, a)
}

func (d Deps) run(ctx context.Context, c rpc.Caller, a core.RunParams) (core.RunResult, error) {
	return d.Apps.Run(ctx, c.Device, a)
}

func (d Deps) pack(_ context.Context, c rpc.Caller, a core.PackageParams) (core.PackageResult, error) {
	return d.Apps.Package(c.Device, a)
}
