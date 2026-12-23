// Package host is the `host.*` methods: this machine's status, its setup
// screen and updating the host itself.
package host

import (
	"context"
	"encoding/json"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/errkind"

	"github.com/repogoapp/host/internal/hostinfo"
	"github.com/repogoapp/host/internal/hostoptions"
	"github.com/repogoapp/host/internal/hostsetup"
	"github.com/repogoapp/host/internal/hostupdate"
	"github.com/repogoapp/host/internal/permissions"
	"github.com/repogoapp/host/internal/power"
	"github.com/repogoapp/host/internal/rpc"
)

type Deps struct {
	Service *hostinfo.Service
	Updates *hostupdate.Updater

	// Setup is this host's release, GitHub, the agent CLIs and what each offers.
	Setup hostsetup.Sources

	// TLSRotate replaces the TLS key phones pin; nil when there is none.
	TLSRotate func() (device.SignedPin, error)

	// Permissions is the macOS permissions the host needs.
	Permissions *permissions.Service

	// Options is what the user switched on for this host.
	Options *hostoptions.Service
}

// OptionsSetParams sets one option, such as external_mcp, to a JSON value.
type OptionsSetParams struct {
	Key   string          `json:"key"`
	Value json.RawMessage `json:"value"`
}

type PermissionsResult struct {
	Permissions []permissions.Permission `json:"permissions" wire:"array"`
}

type PermissionsAskParams struct {
	ID permissions.ID `json:"id"`
}

type SetKeepAwakeParams struct {
	On bool `json:"on"`
}

// SetupParams' refresh re-reads every agent's catalog first, for a picker's
// pull to refresh.
type SetupParams struct {
	Refresh bool `json:"refresh"`
}

// RenameParams names this host for every device; "" goes back to the
// machine's own name.
type RenameParams struct {
	Name string `json:"name"`
}

type UpdateParams struct {
	// Now stops running chats, terminals and actions rather than refusing.
	Now bool `json:"now"`
}

func Register(r *rpc.Router, d Deps) {
	rpc.Add(r, "host.status", d.status)
	// ping answers at once, so a phone can tell a socket that stopped
	// delivering from a host that is slow to answer another call.
	rpc.Add(r, "host.ping", ping)
	// setup is everything an environment's screens ask: this host's release,
	// whose GitHub, which agents are ready, and every model each offers.
	rpc.Add(r, "host.setup", d.setup)
	// rename names this host for every device, and they hear host.name_changed.
	rpc.Add(r, "host.rename", d.rename)
	// Paired: an option can open the environment to the internet, so only a
	// phone the user paired sets one; every device hears host.options_changed.
	rpc.Add(r, "host.options_set", d.optionsSet, rpc.Paired)
	// Detached: a binary swapped with no restart after it is worse than either.
	rpc.Add(r, "host.update", d.update, rpc.Detached)
	// Local: only someone at the machine replaces its key (repogo tls rotate).
	rpc.Add(r, "host.tls_rotate", d.tlsRotate, rpc.Local)
	// Local: repogo permissions, run by someone at the Mac, which macOS asks
	// on behalf of the host itself rather than the terminal.
	rpc.Add(r, "host.permissions", d.permissions, rpc.Local)
	rpc.Add(r, "host.permissions_ask", d.permissionsAsk, rpc.Local)
	// Local: macOS asks for the password on the Mac, for someone at it.
	// Detached: the answer may come after the window that asked has closed.
	rpc.Add(r, "host.keep_awake", keepAwake, rpc.Local)
	rpc.Add(r, "host.set_keep_awake", setKeepAwake, rpc.Local, rpc.Detached)
}

func keepAwake(ctx context.Context, _ rpc.Caller, _ rpc.None) (power.KeepAwake, error) {
	return power.ReadKeepAwake(ctx)
}

func setKeepAwake(ctx context.Context, _ rpc.Caller, p SetKeepAwakeParams) (power.KeepAwake, error) {
	return power.SetKeepAwake(ctx, p.On)
}

func (d Deps) permissions(ctx context.Context, _ rpc.Caller, _ rpc.None) (PermissionsResult, error) {
	return PermissionsResult{Permissions: d.Permissions.List(ctx)}, nil
}

// permissionsAsk asks macOS for one and opens its page in System Settings:
// someone at the Mac asked.
func (d Deps) permissionsAsk(ctx context.Context, _ rpc.Caller, p PermissionsAskParams) (rpc.Ack, error) {
	return rpc.OK, d.Permissions.Ask(ctx, p.ID, true)
}

func ping(context.Context, rpc.Caller, rpc.None) (rpc.Ack, error) { return rpc.OK, nil }

func (d Deps) tlsRotate(context.Context, rpc.Caller, rpc.None) (device.SignedPin, error) {
	if d.TLSRotate == nil {
		return device.SignedPin{}, errkind.New(errkind.NotFound, "this host has no relay, so no TLS key")
	}
	return d.TLSRotate()
}

func (d Deps) rename(_ context.Context, _ rpc.Caller, a RenameParams) (hostinfo.Named, error) {
	return d.Service.Rename(a.Name)
}

func (d Deps) optionsSet(_ context.Context, c rpc.Caller, p OptionsSetParams) (hostoptions.Options, error) {
	return d.Options.Set(p.Key, p.Value, c.Device)
}

func (d Deps) status(context.Context, rpc.Caller, rpc.None) (hostinfo.Status, error) {
	return d.Service.Status(), nil
}

func (d Deps) setup(ctx context.Context, _ rpc.Caller, a SetupParams) (hostsetup.Setup, error) {
	return hostsetup.Snapshot(ctx, d.Setup, a.Refresh), nil
}

func (d Deps) update(ctx context.Context, _ rpc.Caller, a UpdateParams) (hostupdate.Result, error) {
	return d.Updates.Update(ctx, a.Now)
}
