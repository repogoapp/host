// Package host assembles the host's services and owns their lifecycle: New
// builds and wires everything, Listen admits devices, Start runs the workers,
// Close stops them in order. The repogo command and internal/testhost both
// build through New, so tests exercise the wiring production ships.
package host

import (
	"cmp"
	"context"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agents"
	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/chat"
	"github.com/repogoapp/host/internal/chatlive"
	"github.com/repogoapp/host/internal/chatsync"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/hostinfo"
	"github.com/repogoapp/host/internal/hosttls"
	"github.com/repogoapp/host/internal/hostupdate"
	"github.com/repogoapp/host/internal/liveactivity"
	"github.com/repogoapp/host/internal/mcp"
	"github.com/repogoapp/host/internal/notify"
	"github.com/repogoapp/host/internal/passthrough"
	pluginscore "github.com/repogoapp/host/internal/plugins"
	"github.com/repogoapp/host/internal/power"
	"github.com/repogoapp/host/internal/projectsync"
	"github.com/repogoapp/host/internal/projectwatch"
	"github.com/repogoapp/host/internal/push"
	"github.com/repogoapp/host/internal/redact"
	"github.com/repogoapp/host/internal/reminder"
	"github.com/repogoapp/host/internal/remotehost"
	"github.com/repogoapp/host/internal/repogomcp"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/rpc/registry"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/tunnel"
	"github.com/repogoapp/host/internal/wsserver"
)

// Config is where a host keeps its data and the process-level integrations
// production and tests supply differently. Every field is required except
// ProviderRoot, Port and Relay.
type Config struct {
	// State holds the host's own files: databases, identity, settings.
	State string
	// Home is the user's home: the folder picker browses it and env sources bind under it.
	Home string
	// Projects holds clones and new folders.
	Projects string
	// Attachments holds the files sent with prompts; Read alone reaches them.
	Attachments string
	// ProviderRoot, when set, holds every provider's home; empty leaves each its own.
	ProviderRoot string

	// Port, Token and ServerID are the loopback server's; Port 0 picks a free one.
	Port            int
	Token, ServerID string
	// Relay, when set (host:port, as h.repogo.app:443), is the relay phones
	// reach this host through over pinned TLS.
	Relay string
	// RelayRoots verifies the relay's certificate; nil uses the system's.
	RelayRoots *x509.CertPool
	// PushURL, when set (as https://push.repogo.app), is the push service
	// notifications and Live Activities go out through; empty sends none.
	PushURL string
	// DirectPort, with a relay, is where phones also reach this host straight,
	// on the addresses below; zero serves neither.
	DirectPort int
	// Tailnet serves the machine's Tailscale address; LAN its local network's.
	Tailnet, LAN bool
	// DevicePort is where this machine and its containers reach plugin methods
	// opened to `device`; zero serves none.
	DevicePort int

	// Label names this host to its phones.
	Label string
	// PairHost is the site pairing links open on and codes are parked at.
	PairHost string
	// Gateway is the tunnel gateway's host name, with an optional port; Plaintext skips TLS for a local one.
	Gateway          string
	GatewayPlaintext bool

	// Update replaces and restarts the binary; New fills Turns, Terminals, Actions and Builds.
	Update hostupdate.Deps
	// UpdateFailed is why the last update was rolled back, for host.status.
	UpdateFailed string

	// Agents builds the providers: agents.New.
	Agents func(agent.Dependencies) (*agents.Registry, error)
	// PluginsSDK is the plugins SDK's folder on a development host
	// (REPOGO_PLUGINS_SDK), run from source in place of the bundled runtime.
	PluginsSDK string

	// InstallHooks wires the hook helper into each agent's config: notify.EnsureHooks.
	InstallHooks func(*slog.Logger, []notify.Provider)
	// Power keeps the machine awake while wanted reports true: power.New.
	Power func(log *slog.Logger, wanted func() bool, onBattery func(power.Battery)) (Keeper, error)
	// Discovery is how the host finds the others it reaches over SSH, for
	// this host's ID: remotehost.System.
	Discovery func(self string) remotehost.Deps

	Log *slog.Logger
}

// Keeper is the power hold: *power.Keeper, or a test's stand-in.
type Keeper interface {
	hostinfo.Battery
	Run(context.Context)
	Release()
}

// Host is one assembled host. Its exported fields are what callers and tests
// reach the services through.
type Host struct {
	// Services is every service the router serves; Router serves them.
	Services registry.Config
	Router   *rpc.Router
	// ChatDeps is what Services.Chats was built from.
	ChatDeps chat.Deps
	// Pushes routes events to devices; a transport attaches the devices it carries.
	Pushes *emit.Mux

	cfg     Config
	log     *slog.Logger
	ctx     context.Context // ends at Close; every owned worker runs on it
	cancel  context.CancelFunc
	workers sync.WaitGroup
	closers []func()
	closing sync.Once

	// redact is every secret the host handled, masked in what it keeps or shows.
	redact *redact.Vault

	agents   *agents.Registry
	mcps     *mcp.Service
	mgr      *agent.Manager
	sessions *session.Store
	bridge   *notify.Bridge
	keeper   Keeper

	info    *hostinfo.Service
	devices *device.Store
	pairer  *device.Pairer
	emitter *emit.Emitter
	tunnels *tunnel.Service

	// The host's own Bun, which plugins run on and the kit installs with.
	bun *pluginscore.Bun

	db        *store.Store
	announcer *chatlive.Announcer
	live      *chatlive.Manager
	syncer    *chatsync.Syncer
	watch     *projectwatch.Manager

	srv *wsserver.Server
	// Set in New only when there is a relay: the host's TLS key phones pin,
	// and the link to the relay.
	hostTLS *hosttls.Keys
	relay   *passthrough.Listener
	// Nil without a push service (Config.PushURL), as alerts and activities are.
	pushes     push.Sender
	alerts     *push.Notifier
	activities *liveactivity.Driver
	// What a phone should dial, the relay when there is one; set once listening.
	invite atomic.Value
	// RepoGo's own MCP server, and its address on the loopback server once listening.
	tools    *repogomcp.Server
	toolsURL atomic.Value
}

// New builds and wires every service, starting nothing: no worker runs and no
// device is admitted until Listen and Start. A failure releases what was acquired.
func New(parent context.Context, cfg Config) (*Host, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.State, 0o700); err != nil {
		return nil, err
	}
	// The state folder holds every chat; no other account on the machine reads it.
	if err := apphome.Secure(cfg.State); err != nil {
		cfg.Log.Warn("host: couldn't close the state folder to other accounts", "dir", cfg.State, "err", err)
	}
	h := &Host{cfg: cfg, log: cfg.Log, redact: redact.New()}
	h.redact.Add(cfg.Token)
	h.ctx, h.cancel = context.WithCancel(parent)
	// Producers hold the emitter; the mux sends on the device's own socket,
	// on loopback or through the relay.
	h.Pushes = emit.NewMux()
	h.emitter = emit.New(h.Pushes, h.everyDevice, h.log)
	for _, open := range []func() error{h.openStore, h.openAgents, h.openDevices, h.openChats, h.openProjects, h.openTransports} {
		if err := open(); err != nil {
			h.Close()
			return nil, err
		}
	}
	return h, nil
}

func (c Config) validate() error {
	var missing []string
	for _, f := range []struct {
		name  string
		unset bool
	}{
		{"State", c.State == ""}, {"Home", c.Home == ""}, {"Projects", c.Projects == ""},
		{"Attachments", c.Attachments == ""}, {"Token", c.Token == ""}, {"ServerID", c.ServerID == ""},
		{"Label", c.Label == ""}, {"Gateway", c.Gateway == ""},
		{"PairHost", c.PairHost == ""},
		{"Update.Version", c.Update.Version == ""}, {"Update.Root", c.Update.Root == ""},
		{"Update.Marker", c.Update.Marker == ""}, {"Update.Latest", c.Update.Latest == nil},
		{"Update.Stage", c.Update.Stage == nil}, {"Update.Restart", c.Update.Restart == nil},
		{"Agents", c.Agents == nil}, {"InstallHooks", c.InstallHooks == nil}, {"Power", c.Power == nil},
		{"Discovery", c.Discovery == nil}, {"Log", c.Log == nil},
	} {
		if f.unset {
			missing = append(missing, f.name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("host: missing %s", strings.Join(missing, ", "))
	}
	return nil
}

func (h *Host) onClose(fn func()) { h.closers = append(h.closers, fn) }

// spawn runs fn as an owned worker: Close cancels its context and waits for it.
func (h *Host) spawn(fn func(context.Context)) {
	h.workers.Go(func() { fn(h.ctx) })
}

// Listen binds the loopback server; devices are admitted from here on. The
// address tells a caller that asked for Port 0 which port to publish.
func (h *Host) Listen() (*net.TCPAddr, error) {
	addr, err := h.srv.Listen()
	if err != nil {
		return nil, err
	}
	tcp := addr.(*net.TCPAddr)
	h.info.SetPort(tcp.Port)
	h.invite.Store(cmp.Or(h.relayURL(), fmt.Sprintf("ws://127.0.0.1:%d/ws", tcp.Port)))
	h.toolsURL.Store(fmt.Sprintf("http://127.0.0.1:%d%s", tcp.Port, repogomcp.Path))
	return tcp, nil
}

// Start runs every owned worker. Call it once, after New and Listen.
func (h *Host) Start() {
	h.spawn(h.mgr.Watch)
	h.spawn(h.keeper.Run)
	h.spawn(h.watch.Run)
	h.spawn(h.Services.Screens.Watch)
	h.spawn(h.Services.Apps.Watch)
	h.spawn(func(ctx context.Context) { h.live.WatchNotices(ctx, h.bridge) })
	h.spawn(h.syncer.Run)
	h.spawn(h.Services.ProjectSync.Run)
	h.Services.Usage.ReadCommits(commitSource{h.db})
	h.spawn(h.Services.Usage.Run)
	h.spawn(h.Services.AgentUsage.ReadOnDemand)
	h.spawn(func(ctx context.Context) {
		everyMinute(ctx, h.Services.Schedules.Tick, h.Services.Reminders.Tick, h.Services.Uploads.Sweep, h.Services.Connect.Tick)
	})
	h.spawn(h.installKit)
	h.spawn(h.Services.Plugins.RunCrons)
	h.spawn(h.Services.Plugins.RunWorkflows)
	h.spawn(h.bridge.Run)
	h.spawn(h.tunnels.Run)
	h.spawn(h.Services.Assistants.Run)
	h.spawn(h.Services.Actions.Watch)
	if h.cfg.DevicePort != 0 {
		h.spawn(h.serveDevice)
	}
	if h.relay != nil {
		h.spawn(h.serveRelay)
		if h.cfg.DirectPort != 0 && h.cfg.Tailnet {
			h.spawn(func(ctx context.Context) { h.serveDirect(ctx, "tailnet", hostinfo.TailnetIP, h.info.SetTailnet) })
		}
		if h.cfg.DirectPort != 0 && h.cfg.LAN {
			h.spawn(func(ctx context.Context) { h.serveDirect(ctx, "lan", hostinfo.LANIP, h.info.SetLAN) })
		}
	}
	if h.pushes != nil {
		h.spawn(func(ctx context.Context) { h.activities.Run(ctx) })
		h.spawn(func(ctx context.Context) { h.Services.Activities.Run(ctx, h.pushes) })
	}
}

// tlsKey is the key phones pin now, for host.status; nil without a relay.
func (h *Host) tlsKey() *hostinfo.TLSKey {
	if h.hostTLS == nil {
		return nil
	}
	pin := h.hostTLS.Current().Pin
	return &hostinfo.TLSKey{SPKI: hex.EncodeToString(pin.SPKI), Counter: pin.Counter}
}

// rotateTLS replaces the TLS key phones pin, for one that may have leaked: new
// invites carry the new pin, and connected phones are dropped. Every phone must
// pair again, since none trusts the new key.
func (h *Host) rotateTLS() (device.SignedPin, error) {
	if h.hostTLS == nil {
		return device.SignedPin{}, errkind.New(errkind.NotFound, "this host has no relay, so no TLS key")
	}
	next, err := h.hostTLS.Rotate()
	if err != nil {
		return device.SignedPin{}, err
	}
	h.pairer.SetTLSPin(next.Pin)
	// The reusable invite carries the old pin; a phone pairing from it would
	// pin the retired key. A new link carries the new one.
	if err := h.pairer.RevokeReusable(); err != nil {
		h.log.Warn("relay: ending the reusable invite after rotation", "err", err)
	}
	h.srv.CloseRemote()
	h.log.Info("relay: TLS key rotated", "counter", next.Pin.Counter)
	return next.Pin, nil
}

// serveRelay holds the link to the relay and serves the phones it routes
// here, over this host's pinned TLS, until ctx ends.
func (h *Host) serveRelay(ctx context.Context) {
	passthrough.Listen(ctx, h.relay)
	defer h.relay.Close()
	h.log.Info("relay: serving", "relay", h.cfg.Relay, "host", string(h.devices.Identity().ID)+"."+h.relayName())
	if err := h.srv.ServeRemote(h.relay, h.hostTLS.Config()); err != nil && ctx.Err() == nil {
		h.log.Warn("relay: stopped", "err", err)
	}
}

// DefaultDirectPort is where a host serves phones on Tailscale and the LAN.
// Fixed, so the address a phone saved still works after a restart.
const DefaultDirectPort = 47443

// addressCheck is how often serveDirect looks for its address to change.
const addressCheck = 15 * time.Second

// serveDirect serves phones on one address, the tailnet's or the LAN's, over
// the relay's pinned TLS, following it as it changes. It binds that address
// alone, never every interface, and tells record what it serves.
func (h *Host) serveDirect(ctx context.Context, name string, address func() string, record func(ip string, port int)) {
	var (
		ip  string
		lis net.Listener
	)
	stop := func() {
		if lis != nil {
			lis.Close()
			lis = nil
		}
		record("", 0)
	}
	defer stop()
	ticker := time.NewTicker(addressCheck)
	defer ticker.Stop()
	for {
		if now := address(); now != ip {
			stop()
			ip = now
			if ip != "" {
				addr := net.JoinHostPort(ip, strconv.Itoa(h.cfg.DirectPort))
				l, err := net.Listen("tcp", addr)
				if err != nil {
					h.log.Warn(name+": listen", "addr", addr, "err", err)
				} else {
					lis = l
					record(ip, h.cfg.DirectPort)
					h.log.Info(name+": serving", "addr", addr)
					go h.srv.ServeRemote(l, h.hostTLS.Config())
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// DefaultDevicePort is where this machine and its containers reach plugin
// methods opened to `device`. Fixed, so a container is told it once.
const DefaultDevicePort = 47444

// serveDevice serves plugin methods opened to `device` on loopback and on each
// container network's gateway, binding a gateway when a container brings it up.
// Never the LAN: no key is asked here, so the network is the boundary.
func (h *Host) serveDevice(ctx context.Context) {
	srv := &http.Server{Handler: http.HandlerFunc(h.Services.Plugins.ServeDevice), ReadHeaderTimeout: 10 * time.Second}
	defer srv.Close()
	// Each network tried, by the address served on it, with its listener; nil
	// when it couldn't bind, so it isn't retried until the address goes and comes back.
	bound := map[netip.Prefix]net.Listener{}
	ticker := time.NewTicker(addressCheck)
	defer ticker.Stop()
	for {
		want := append([]netip.Prefix{netip.MustParsePrefix("127.0.0.1/8")}, hostinfo.ContainerNetworks(ctx)...)
		for network, l := range bound {
			if !slices.Contains(want, network) {
				if l != nil {
					l.Close()
				}
				delete(bound, network)
			}
		}
		for _, network := range want {
			if _, tried := bound[network]; tried {
				continue
			}
			addr := net.JoinHostPort(network.Addr().String(), strconv.Itoa(h.cfg.DevicePort))
			l, err := net.Listen("tcp", addr)
			if err != nil {
				h.log.Warn("device: listen", "addr", addr, "err", err)
				bound[network] = nil
				continue
			}
			bound[network] = l
			h.log.Info("device: serving", "addr", addr)
			go srv.Serve(callersFrom{l, network.Masked()})
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// callersFrom accepts only callers inside network: the machine takes packets
// for an address on any interface unless the system says otherwise, so being
// bound to a container's gateway doesn't keep the LAN out.
type callersFrom struct {
	net.Listener
	network netip.Prefix
}

func (l callersFrom) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if from, err := netip.ParseAddrPort(c.RemoteAddr().String()); err == nil && l.network.Contains(from.Addr().Unmap()) {
			return c, nil
		}
		c.Close()
	}
}

// relayName is the relay's host name: phones dial <host id>.<relayName>.
func (h *Host) relayName() string {
	name, _, err := net.SplitHostPort(h.cfg.Relay)
	if err != nil {
		return h.cfg.Relay
	}
	return name
}

// relayURL is where an invite says the host is, empty with no relay.
func (h *Host) relayURL() string {
	if h.cfg.Relay == "" {
		return ""
	}
	return "wss://" + h.relayName() + "/ws"
}

// everyMinute calls each tick at start and then on every minute boundary
// until ctx ends: schedules and reminders are due on the minute, and share
// this one clock.
func everyMinute(ctx context.Context, ticks ...func(context.Context, time.Time)) {
	for {
		now := time.Now()
		for _, tick := range ticks {
			tick(ctx, now)
		}
		now = time.Now()
		timer := time.NewTimer(now.Truncate(time.Minute).Add(time.Minute).Sub(now))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// remind pushes a reminder come due to the phones, where there's a push
// service to send it.
func (h *Host) remind(ctx context.Context, a reminder.Alert) {
	if h.alerts != nil {
		go h.alerts.Reminder(ctx, a)
	}
}

// shutdownGrace bounds how long Close waits for loopback requests in flight.
const shutdownGrace = 5 * time.Second

// stopGrace bounds how long Close waits for workers once their context ends.
// One stuck in a call that cannot be cancelled must not keep an update from
// restarting the host.
const stopGrace = 20 * time.Second

// turnStopGrace bounds how long Close waits for running turns to settle.
const turnStopGrace = 10 * time.Second

// stopTurns ends every running turn before what they write to closes. The
// host's context is already cancelled when closers run, so it waits on a copy
// that is not.
func (h *Host) stopTurns() {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(h.ctx), turnStopGrace)
	defer cancel()
	if err := h.mgr.StopAll(ctx); err != nil {
		h.log.Warn("stopping turns at shutdown", "err", err)
	}
}

// Close stops admitting devices, cancels the host's context, waits for every
// owned worker, and only then releases what they use, newest first. Safe to
// call more than once and after a failed New.
func (h *Host) Close() {
	h.closing.Do(func() {
		if h.srv != nil {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(h.ctx), shutdownGrace)
			if err := h.srv.Shutdown(ctx); err != nil && !errors.Is(err, context.DeadlineExceeded) {
				h.log.Warn("loopback shutdown", "err", err)
			}
			cancel()
		}
		h.cancel()
		if !waitWithin(&h.workers, stopGrace) {
			// What they use stays open under them; the process is about to end.
			h.log.Error("workers did not stop; leaving them to the exit", "grace", stopGrace, "goroutines", goroutines())
			return
		}
		for i := len(h.closers) - 1; i >= 0; i-- {
			h.closers[i]()
		}
	})
}

// projectsChanged sends a projectsync pass's moved rows to every phone, each
// stamped with this host as projects.list stamps them.
func (h *Host) projectsChanged(c store.ProjectChange) {
	host := string(h.devices.Identity().ID)
	for i := range c.Changed {
		c.Changed[i].HostID = host
	}
	h.emitter.All(projectsync.Changed{Projects: c.Changed, Removed: c.Removed})
}

// everyDevice is who hears a change to what every device lists.
func (h *Host) everyDevice() []device.ID {
	return device.Recipients(h.devices.Peers(), h.Pushes.Attached())
}

// waitWithin waits for wg, and reports false if d passes first.
func waitWithin(wg *sync.WaitGroup, d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// goroutines is every goroutine's stack, grouped, for the log of a stop that hung.
func goroutines() string {
	var b strings.Builder
	_ = pprof.Lookup("goroutine").WriteTo(&b, 1)
	return b.String()
}
