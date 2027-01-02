package host

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	pluginscore "github.com/repogoapp/host/internal/plugins"

	"github.com/repogoapp/host/internal/actions"
	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agentcatalog"
	"github.com/repogoapp/host/internal/agentusage"
	"github.com/repogoapp/host/internal/api"
	"github.com/repogoapp/host/internal/approvals"
	"github.com/repogoapp/host/internal/apps"
	"github.com/repogoapp/host/internal/assistants"
	"github.com/repogoapp/host/internal/chat"
	"github.com/repogoapp/host/internal/chatlive"
	"github.com/repogoapp/host/internal/chatsync"
	"github.com/repogoapp/host/internal/chatwire"
	"github.com/repogoapp/host/internal/clientprompt"
	"github.com/repogoapp/host/internal/clitool"
	"github.com/repogoapp/host/internal/connect"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/envsource"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/files"
	"github.com/repogoapp/host/internal/forward"
	gitcore "github.com/repogoapp/host/internal/git"
	ghcore "github.com/repogoapp/host/internal/github"
	"github.com/repogoapp/host/internal/handshake"
	"github.com/repogoapp/host/internal/hints"
	"github.com/repogoapp/host/internal/hostinfo"
	"github.com/repogoapp/host/internal/hostoptions"
	"github.com/repogoapp/host/internal/hostsetup"
	"github.com/repogoapp/host/internal/hosttls"
	"github.com/repogoapp/host/internal/hostupdate"
	"github.com/repogoapp/host/internal/liveactivity"
	"github.com/repogoapp/host/internal/mcp"
	"github.com/repogoapp/host/internal/notify"
	"github.com/repogoapp/host/internal/permissions"
	"github.com/repogoapp/host/internal/ports"
	"github.com/repogoapp/host/internal/power"
	"github.com/repogoapp/host/internal/project"
	"github.com/repogoapp/host/internal/projectsync"
	"github.com/repogoapp/host/internal/projectwatch"
	"github.com/repogoapp/host/internal/push"
	"github.com/repogoapp/host/internal/pushservice"
	"github.com/repogoapp/host/internal/release"
	"github.com/repogoapp/host/internal/reminder"
	"github.com/repogoapp/host/internal/remotehost"
	"github.com/repogoapp/host/internal/repogomcp"
	"github.com/repogoapp/host/internal/rpc"
	devicesrpc "github.com/repogoapp/host/internal/rpc/devices"
	pairingrpc "github.com/repogoapp/host/internal/rpc/pairing"
	"github.com/repogoapp/host/internal/rpc/registry"
	screensrpc "github.com/repogoapp/host/internal/rpc/screens"
	"github.com/repogoapp/host/internal/schedule"
	"github.com/repogoapp/host/internal/screens"
	"github.com/repogoapp/host/internal/service"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/shipping"
	"github.com/repogoapp/host/internal/stepactivity"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/swiftpreview"
	"github.com/repogoapp/host/internal/terminal"
	"github.com/repogoapp/host/internal/thumbnail"
	"github.com/repogoapp/host/internal/tunnel"
	"github.com/repogoapp/host/internal/uploads"
	"github.com/repogoapp/host/internal/wsserver"
	"github.com/repogoapp/host/tunnelwire"
)

func (h *Host) state(name ...string) string {
	return filepath.Join(append([]string{h.cfg.State}, name...)...)
}

// openStore opens the chat cache and state.db before every service that
// keeps rows there, so it closes after them.
func (h *Host) openStore() error {
	var err error
	h.db, err = store.Open(h.state())
	if err != nil {
		return fmt.Errorf("open chat cache: %w", err)
	}
	h.onClose(func() { h.db.Close() })
	for _, name := range h.db.Kept() {
		h.log.Warn("store: keeping a state.db table or column state.sql doesn't name", "name", name)
	}
	return nil
}

// openAgents builds the providers and what reads them: MCP servers and transcripts.
func (h *Host) openAgents() error {
	if err := h.openTools(); err != nil {
		return err
	}
	var err error
	h.agents, err = h.cfg.Agents(agent.Dependencies{
		Context: h.ctx,
		Root:    h.cfg.ProviderRoot,
		State:   h.state("agents"),
		Env:     []string{notify.OriginEnv + "=" + string(notify.OriginApp)},
		// h.mcps is opened below; a turn cannot start before New returns.
		MCP: h.mcpForTurn,
		// The CLI accounts the project picked; the inventory opens later too.
		ProjectEnv: h.projectEnv,
		Tools:      h.tools,
		// Read when a session starts, so a phone's latest devices.hello counts.
		// With RepoGo's tools off on this environment, the agent runs as it would
		// in a terminal: nothing added to its system prompt.
		Instructions: func(req agent.TurnRequest) string {
			if !h.tools.On(req.Cwd) {
				return ""
			}
			prompt := repogomcp.ChatsPrompt(req.Parent != "") + repogomcp.WorktreePrompt(gitcore.PlaceholderBranch(req.Cwd))
			client, ok := h.devices.Client(req.Device)
			if !ok {
				return prompt
			}
			return prompt + clientprompt.For(client, h.plugins(), h.mcps.Keys(req.Cwd))
		},
		Log: h.log,
	})
	if err != nil {
		return err
	}
	h.onClose(h.agents.Close)
	h.mcps, err = mcp.Open(h.state("mcp.json"), h.emitter)
	if err != nil {
		return err
	}
	h.sessions = session.NewStore(h.agents.Sessions...)
	h.cfg.InstallHooks(h.log, h.agents.Hooks)

	s := &h.Services
	s.Agents = h.agents.Providers
	s.AgentUsage = agentusage.New(h.agents.Usage...)
	s.AgentCatalog = agentcatalog.New(h.log, h.agents.Catalogs...)
	// Its own database: the chat cache is disposable, and this is history the
	// transcripts may no longer hold.
	s.Usage, err = shipping.Open(h.ctx, h.state("usage.db"), h.state("cache", "model-rates.json"), h.agents.Shipping...)
	if err != nil {
		return fmt.Errorf("open usage ledger: %w", err)
	}
	s.Usage.FetchPricesWhile(h.looksForUpdates)
	h.onClose(func() { s.Usage.Close() })
	s.MCP = h.mcps
	s.Events = h.emitter
	s.TestAlert = h.testAlert
	s.Log = h.log
	return nil
}

// testAlert pushes a developer's alert; a host with no push service sends none.
func (h *Host) testAlert(ctx context.Context, to device.ID, a push.TestAlert) (int, error) {
	if h.alerts == nil {
		return 0, errkind.ErrUnavailable.Errorf("this host has no push service to send alerts through")
	}
	return h.alerts.Test(ctx, to, a), nil
}

// mcpForTurn is the MCP servers a turn gets, their credentials remembered so
// a plugin or agent that prints one leaves no copy in a log.
func (h *Host) mcpForTurn(ctx context.Context, cwd string) []agent.MCPServer {
	servers := h.mcps.ForTurn(ctx, cwd)
	for _, s := range servers {
		for _, hd := range s.Headers {
			h.redact.Add(hd.Value, strings.TrimPrefix(hd.Value, "Bearer "))
		}
	}
	return servers
}

// openTools builds RepoGo's own MCP server. What it reaches (the switch, the
// phones, the address) is opened after it and read only when a turn calls it.
func (h *Host) openTools() error {
	browser := repogomcp.NewBrowser(repogomcp.BrowserConfig{
		// A paired phone, or the desktop app on its local token: unpaired, so
		// only while its socket is open; a local id can't be woken by push.
		App: func(d device.ID) bool {
			_, err := h.devices.Peer(d)
			return err == nil || h.online(d)
		},
		Send: func(d device.ID, req repogomcp.Request) bool { return h.emitter.To(d, req) == nil },
		Alert: func(d device.ID, req repogomcp.Request) {
			if h.alerts != nil {
				go h.alerts.BrowserRequest(h.ctx, d, req.RequestID)
			}
		},
	})
	// Plugins run on the host's own Bun, apart from the user's.
	h.bun = &pluginscore.Bun{Dir: h.state("bun"), Log: h.log}
	h.Services.Plugins = pluginscore.New(h.ctx, pluginscore.Config{
		Runtime: h.pluginsRuntime(), Bun: h.bun, Socket: h.state("plugins.sock"), DataDir: h.state("plugin-data"),
		Global: h.state("plugins"), Crons: h.state("crons.json"), LogsPath: h.state("plugin-logs.db"), Redact: h.redact,
		Notify: func(n pluginscore.Notice) {
			if h.alerts != nil {
				go h.alerts.Plugin(h.ctx, push.PluginNotice(n))
			}
		},
		Events: h.emitter,
		Keys:   h.db,
		KeyChanged: func(c pluginscore.KeyChange) {
			if h.alerts != nil {
				go h.alerts.PluginKey(h.ctx, c.Plugin, c.Made, c.By)
			}
		},
		// The identity opens after this; it's read only once requests arrive.
		HostID:     func() string { return string(h.devices.Identity().ID) },
		DevicePort: h.cfg.DevicePort,
		// The options are read just after this, before any request arrives.
		PublicOn: func() bool { return h.Services.Options.On(hostoptions.KeyPublicPlugins) },
		Host:     h.pluginHost,
		Log:      h.log,
	})
	h.onClose(h.Services.Plugins.Close)
	// A change tells every phone and re-checks whether the gateway is needed;
	// the tunnels open after this. The routes (serveWhile) follow it themselves.
	options := hostoptions.New(h.db, map[string]bool{
		hostoptions.KeyTailscale: h.cfg.Tailnet, hostoptions.KeyLAN: h.cfg.LAN,
	}, func(o hostoptions.Options) {
		h.emitter.All(hostoptions.Changed(o))
		if h.tunnels != nil {
			h.tunnels.Wake()
		}
		if h.cfg.SaveDirect != nil {
			if err := h.cfg.SaveDirect(*o.LAN, *o.Tailscale); err != nil {
				h.log.Warn("options: couldn't keep the direct routes for an older release", "err", err)
			}
		}
	})
	if err := options.Load(); err != nil {
		return fmt.Errorf("read host options: %w", err)
	}
	h.Services.Options = options
	// The identity opens after this; both are read only once requests arrive.
	hostID := func() string { return string(h.devices.Identity().ID) }
	h.Services.MCPTokens = repogomcp.NewTokens(repogomcp.TokensConfig{
		// Outside apps reach the server only while Connected Apps is on.
		Store: h.db, On: func() bool { return options.On(hostoptions.KeyExternalMCP) }, Events: h.emitter, HostID: hostID,
		Alerts: appAlerts{h},
		URL: func() string {
			return "https://" + tunnelwire.EnvLabel(hostID()) + "." + tunnel.Domain + repogomcp.Path
		},
		ServesPlugin: h.servesPluginMCP,
		SignedOut:    h.stopAppTurns,
	})
	asked, err := approvals.OpenStore(h.state("approvals.db"), time.Now())
	if err != nil {
		return err
	}
	h.onClose(func() { asked.Close() })
	h.Services.Approvals = approvals.New(approvals.Config{
		Events: h.emitter, Store: asked, Log: h.log,
		// One device's question alerts it alone, and only when its app isn't
		// connected to be told.
		Notify: func(a approvals.Approval) {
			if a.To != "" && h.online(device.ID(a.To)) {
				return
			}
			if h.alerts != nil {
				go h.alerts.Approval(h.ctx, a)
			}
		},
	})
	h.tools = repogomcp.New(repogomcp.Config{
		URL:     func() string { u, _ := h.toolsURL.Load().(string); return u },
		On:      func(string) bool { return h.mcps.BuiltinOn(mcp.BuiltinID) },
		Browser: browser, Plugins: h.Services.Plugins, MCP: func() *mcp.Service { return h.mcps },
		Router: func() *rpc.Router { return h.Router }, Log: h.log,
		// Both are built after this, and read only once a turn calls a tool.
		Hosts:  func() *remotehost.Service { return h.Services.Hosts },
		HostID: func() string { return string(h.devices.Identity().ID) },
		Tokens: h.Services.MCPTokens, Approvals: h.Services.Approvals, Home: h.cfg.Home,
	})
	h.Services.Browser = browser
	return nil
}

// appAlerts pushes the phones about apps outside RepoGo, in the background,
// since its callers hold locks or a page's reply and a push can wait on the
// network. The other pushes here go the same way.
type appAlerts struct{ h *Host }

func (a appAlerts) Asking(s repogomcp.SignIn) {
	if a.h.alerts != nil {
		go a.h.alerts.SignInAsking(a.h.ctx, push.SignInAsked{App: s.Client, RedirectHost: s.RedirectHost, ID: s.ID})
	}
}

func (a appAlerts) Connected(c repogomcp.Connected) {
	if a.h.alerts != nil {
		go a.h.alerts.AppConnected(a.h.ctx, push.AppConnected{App: c.App, Plugin: c.Plugin, Tools: toolsSaid(c.Tools), By: c.By})
	}
}

func (a appAlerts) Revoked(app string, by device.ID) {
	if a.h.alerts != nil {
		go a.h.alerts.AppRevoked(a.h.ctx, app, by)
	}
}

func (a appAlerts) Copied(app string) {
	if a.h.alerts != nil {
		go a.h.alerts.AppTokenCopied(a.h.ctx, app)
	}
}

// toolsSaid is what a connected app may call, as its alert says it: "all
// tools", or how many.
func toolsSaid(tools []string) string {
	switch {
	case slices.Contains(tools, "*"):
		return "all tools"
	case len(tools) == 1:
		return "1 tool"
	default:
		return strconv.Itoa(len(tools)) + " tools"
	}
}

// servesPluginMCP reports whether plugin serves itself as an MCP server.
func (h *Host) servesPluginMCP(plugin string) bool {
	d, err := h.Services.Plugins.Detail(h.ctx, "", plugin)
	return err == nil && d.MCP
}

// isMCPPath is RepoGo's MCP server, a plugin's own, or their sign-in.
func isMCPPath(path string) bool {
	_, isPlugin := tunnelwire.MCPPluginOf(path)
	return isPlugin || path == repogomcp.Path || tunnelwire.IsOAuthPath(path)
}

// envRoutes is what the environment's public address serves: RepoGo's MCP
// server for outside apps at /mcp/repogo, a plugin's own at /mcp/<plugin>
// (paths the gateway already passes as plugin routes), their sign-in, and
// the plugins' own HTTP methods.
type envRoutes struct{ h *Host }

// A host that serves outside apps keeps the gateway up, so an app can sign
// in before any token exists.
func (e envRoutes) HasRoutes() bool {
	return e.h.Services.MCPTokens.On() || e.h.Services.Plugins.HasRoutes()
}

func (e envRoutes) ServeHTTP(ctx context.Context, route tunnelwire.PluginRoute, req *http.Request) (*http.Response, error) {
	tokens := e.h.Services.MCPTokens
	var serve http.HandlerFunc
	if tokens.On() {
		plugin, isPlugin := tunnelwire.MCPPluginOf(req.URL.Path)
		switch {
		case tunnelwire.IsOAuthPath(req.URL.Path):
			serve = tokens.ServeOAuth
		case req.URL.Path == repogomcp.Path:
			serve = e.h.tools.ServeExternal
		case isPlugin:
			serve = func(w http.ResponseWriter, r *http.Request) { e.h.tools.ServePlugin(w, r, plugin) }
		}
	}
	// Off, MCP and sign-in paths are refused here, never passed to a plugin.
	if serve == nil && isMCPPath(req.URL.Path) {
		return nil, tunnel.ErrNoRoute
	}
	if serve == nil {
		if route.Plugin == "" {
			return nil, tunnel.ErrNoRoute
		}
		return e.h.Services.Plugins.ServeHTTP(ctx, route, req)
	}
	// The tunnel takes a whole *http.Response, as the plugins answer; the
	// recorder turns these handlers' writes into one.
	rec := httptest.NewRecorder()
	serve(rec, req.WithContext(ctx))
	return rec.Result(), nil
}

// pluginHost runs a plugin's ctx.host as the host's own device; the router
// keeps a plugin caller to the methods marked rpc.Tool or rpc.Plugins, and a
// read to the ones that read.
func (h *Host) pluginHost(ctx context.Context, plugin, method string, params json.RawMessage, access pluginscore.HostAccess) (json.RawMessage, error) {
	if h.Router == nil {
		return nil, rpc.ErrUnavailable
	}
	caller := rpc.Caller{
		Device: h.devices.Identity().ID, Scope: rpc.ScopeLocal, Plugin: plugin,
		PluginRead: access.ReadOnly, PluginConfirmed: access.Confirmed,
	}
	// A tap from the CLI or a removed phone has no app to ask: its questions
	// go to every phone, as an agent's do.
	if d := device.ID(access.Device); d != "" {
		if _, err := h.devices.Peer(d); err == nil || h.online(d) {
			caller.PluginDevice = d
		}
	}
	return h.Router.Call(ctx, caller, method, params)
}

// openDevices opens the paired devices and what reaches them: pushes, power,
// tunnels, and the host's own info.
func (h *Host) openDevices() error {
	var err error
	h.devices, err = device.Open(h.state("device.json"))
	if err != nil {
		return err
	}
	// A paired device expects an answer, so the host keeps the machine awake for it.
	h.keeper, err = h.cfg.Power(h.log, func() bool { return len(h.devices.Peers()) > 0 }, h.batteryChanged)
	if err != nil {
		return err
	}
	h.onClose(h.keeper.Release)
	h.info = hostinfo.New(hostinfo.Deps{
		HostID: string(h.devices.Identity().ID), DefaultName: h.cfg.Label,
		// The store opens after this; the name is read only once requests arrive.
		SavedName: h.savedHostName, SaveName: func(name string) error { return h.db.SetHostName(name) },
		NameChanged: func(ev hostinfo.NameChanged) { h.emitter.All(ev) },
		// The options open after this, like the name.
		LooksForUpdates: h.looksForUpdates,
		Power:           h.keeper, Relay: h.relayLinked, UpdateFailed: h.cfg.UpdateFailed,
		Trash: files.TrashDir(runtime.GOOS, h.cfg.Home) != "", TLSKey: h.tlsKey,
		Screens:      func() bool { return screens.Supported(h.ctx) },
		SwiftPreview: func() bool { return swiftpreview.Supported(h.ctx) },
		// Assembled after this; read only once requests arrive.
		UpdateWaiting: func() *hostupdate.Waiting { return h.Services.Updates.Waiting() },
	})
	h.pairer, err = device.OpenPairer(h.devices, h.state("pair-reusable.json"), h.info.Name)
	if err != nil {
		return fmt.Errorf("reusable invite: %w", err)
	}
	// Reusable invites are for App Review's machine, which runs a development
	// build; a release host ends one an earlier development build left.
	if !release.IsDev() {
		if err := h.pairer.RevokeReusable(); err != nil {
			return fmt.Errorf("reusable invite: %w", err)
		}
	}
	h.log.Info("device identity", "id", h.devices.Identity().ID,
		"peers", len(h.devices.Peers()))
	h.hostTLS, err = hosttls.Open(h.state("tls-key.json"), h.devices.Identity())
	if err != nil {
		return fmt.Errorf("TLS key: %w", err)
	}
	h.pairer.SetTLSPin(h.hostTLS.Current().Pin)

	h.devices.OnRevoke(func(r device.Revoked) {
		h.emitter.All(devicesrpc.Changed{})
		if h.alerts != nil {
			go h.alerts.DeviceRemoved(h.ctx, r.Device, r.By)
		}
	})
	h.pairer.OnComplete(func(done device.Paired) {
		h.emitter.All(devicesrpc.Changed{})
		if done.InviteID != "" {
			h.emitter.All(pairingrpc.Completed{InviteID: done.InviteID})
		}
		if h.alerts != nil {
			go h.alerts.DevicePaired(h.ctx, done.Device)
		}
	})

	// Public tunnels: dialled only while one is open; every phone sees the list.
	h.tunnels, err = tunnel.Open(tunnel.Config{
		Path: h.state("tunnels.json"), Identity: h.devices.Identity(), Peers: h.devices,
		Gateway: h.cfg.Gateway, Plaintext: h.cfg.GatewayPlaintext,
		Events: h.emitter, OwnPort: h.info.Port, DevicePort: h.cfg.DevicePort,
		// The options open after this; it's asked only once the host runs.
		On:      func() bool { return h.Services.Options.On(hostoptions.KeyRelay) },
		Plugins: envRoutes{h}, Log: h.log,
	})
	if err != nil {
		return err
	}

	s := &h.Services
	s.Host = h.info
	s.Devices = h.devices
	s.Pairer = h.pairer
	s.TLSRotate = h.rotateTLS
	s.Online = h.online
	s.PushChanged = h.pushChanged
	s.Activities = stepactivity.New(h.devices, h.log)
	// Resolved late: the listener has not picked a port yet.
	s.Addr = func() string { addr, _ := h.invite.Load().(string); return addr }
	s.DirectAddr = h.directAddress
	s.PairHost = h.cfg.PairHost
	s.Fetcher = forward.NewFetcher(h.log)
	s.Pipes = forward.NewPipes(h.emitter, h.log)
	s.Screens = screens.NewManager(h.emitter, h.log)
	// A permission granted after the host started reaches it only through a
	// restart: under launchd the host makes it once idle.
	s.Permissions = &permissions.Service{Probe: permissions.ExecProbe, AskProbe: permissions.ExecAsk, Log: h.log}
	if service.Supervised() {
		// Updates is assembled after this; a grant comes only once the host runs.
		s.Permissions.Restart = func(ctx context.Context, before func()) { h.Services.Updates.RestartWhenIdle(ctx, before) }
	}
	s.Permissions.Enable()
	h.onClose(s.Permissions.Close)
	s.Assistants = assistants.New(h.emitter, h.log)
	s.Assistants.Permissions = s.Permissions
	s.Permissions.Targets = s.Assistants.ControlTargets
	// A voice assistant a device started ends once it stops showing the Mac.
	s.Screens.OnDisplayStreams(s.Assistants.DeviceShows)
	s.Assistants.WatchDevices(s.Screens.ShowsDisplay)
	s.Screens.RestoreAudio()
	h.onClose(s.Screens.Close)
	s.Tunnels = h.tunnels
	discovery := h.cfg.Discovery(string(h.devices.Identity().ID))
	discovery.AuthorizedPath = h.state(remotehost.AuthorizedFile)
	discovery.Changed = func() { h.emitter.All(remotehost.Changed{}) }
	discovery.Log = h.log
	s.Hosts = remotehost.NewService(discovery)
	s.AgentTools = h.tools
	return nil
}

// stopAppTurns stops what an outside app set going once it's signed out: the
// running and queued turns it sent, so shell work it asked for doesn't carry
// on after its tools are gone.
func (h *Host) stopAppTurns(app string) {
	for _, st := range h.mgr.List() {
		if st.App != app || (st.State != agent.StateQueued && st.State != agent.StateRunning) {
			continue
		}
		if err := h.mgr.Stop(st.TurnID); err != nil && !errors.Is(err, agent.ErrNotFound) {
			h.log.Warn("stopping a signed-out app's turn failed", "turn", st.TurnID, "err", err)
		}
	}
}

// sessionOpened streams a turn once its chat has an id. A chat another chat's
// agent started is marked first, so no device lists it in the drawer.
func (h *Host) sessionOpened(st agent.TurnStatus) {
	// A background turn can arrive from a terminal after its range closed.
	native := store.ChatID(agent.ChatID(st.Agent, st.SessionID))
	alias := h.db.HookAlias(native)
	if alias == "" {
		return
	}
	if alias != native {
		st.ChatID = string(alias)
	}
	if st.Parent != "" {
		if err := h.db.SetChatParent(store.ChatID(st.ChatID), store.ChatID(st.Parent)); err != nil {
			h.log.Error("marking the chat's parent failed", "chat", st.ChatID, "parent", st.Parent, "err", err)
		}
	}
	// Kept a day, so turns.get finds the chat after the turn is forgotten.
	if err := h.db.SetTurnChat(st.TurnID, store.ChatID(st.ChatID), time.Now().UnixMilli()); err != nil {
		h.log.Error("recording the turn's chat failed", "turn", st.TurnID, "chat", st.ChatID, "err", err)
	}
	h.live.StreamTurn(store.ChatID(st.ChatID), st.TurnID, st.Prompt, st.Attachments)
}

// openChats wires the turn manager and hook bridge into the chat cache and
// the live streams.
func (h *Host) openChats() error {
	h.trackAgentTime()
	if n, err := h.db.InterruptOrphans(time.Now()); err != nil {
		h.log.Error("settling orphaned turns failed", "err", err)
	} else if n > 0 {
		h.log.Info("settled orphaned turns", "chats", n)
	}

	h.announcer = chatlive.NewAnnouncer(h.devices, h.emitter, h.db, h.Services.AgentCatalog.ModelLabel, h.log)
	h.syncer = chatsync.New(h.sessions, h.db, h.log)
	// h.live streams the manager's turns, so it comes after; no turn runs before New returns.
	h.mgr = agent.NewManager(h.log, agent.Hooks{
		// Every turn this host runs streams through here, not its callers: a
		// chat started here has no id to stream under until the agent opens it.
		Session:   h.sessionOpened,
		Status:    h.syncer.ObserveTurn,
		SaveQueue: h.db.SaveQueue,
		HookAlias: func(native string) string { return string(h.db.HookAlias(store.ChatID(native))) },
		// No queued turn starts before the service exists: restored ones are held.
		Open: func(ctx context.Context, turnID string, req agent.TurnRequest) error {
			return h.Services.Chats.OpenQueued(ctx, turnID, req)
		},
	}, h.agents.Adapters...)
	// Turns a previous run left queued come back held, after InterruptOrphans
	// has ended the turns they waited behind.
	queues, err := h.db.LoadQueues()
	if err != nil {
		return fmt.Errorf("load queued turns: %w", err)
	}
	h.mgr.Restore(queues)
	// Closers run newest first, so this one runs before the database's: running
	// turns stop and settle into an open store, and queued ones are held in
	// state.db for the next start, as an update leaves them.
	h.onClose(h.stopTurns)
	wire := chatwire.New(h.agents.Labelers)
	wire.ModelLabel = h.Services.AgentCatalog.ModelLabel
	h.db.SameRow(wire.SameRow)
	h.live = chatlive.New(h.ctx, chatlive.Deps{
		Sessions: h.sessions, Store: h.db, Emit: h.emitter, Turns: h.mgr, Log: h.log,
		Attention: h.attention,
		Wire:      wire,
		Children:  h.syncer,
		Client: func(id device.ID) device.Client {
			client, ok := h.devices.Client(id)
			if !ok {
				// Let in by the local token, and never said what it is.
				return device.Client{Platform: "local"}
			}
			return client
		},
	})
	h.syncer.OnChildren(h.live.ChildrenChanged)
	// Terminal turns stream through the MessageDisplay hook; Stop closes them.
	h.bridge, err = notify.NewBridge(h.state("notify"), h.recordHook, h.live.Display, h.agents.Hooks...)
	if err != nil {
		return err
	}

	// Reading a model list spawns the agent's CLI; do it now, off the start
	// path, so the first phone to ask is answered from cache.
	var kinds []agent.Kind
	for _, a := range h.mgr.Agents() {
		kinds = append(kinds, a.Kind)
	}
	go h.Services.AgentCatalog.Warm(h.ctx, kinds)

	s := &h.Services
	s.Runner = h.mgr
	s.Store, s.Live, s.Wire = h.db, h.live, wire
	return nil
}

// openProjects opens what works on the user's projects: files, git, GitHub,
// terminals, actions, environments, chats and host updates.
func (h *Host) openProjects() error {
	// The projects layout is a root source as well: a fresh clone has no chat in it yet.
	layout := ghcore.NewLayout(h.cfg.Projects)
	// Git, projects, terminals and actions all share Files' containment. The
	// folder picker browses home and the drives plugged in, and makes what it
	// picks a root (h.db).
	projectFiles := files.New(files.Config{
		Roots: files.Union(h.db, layout), Home: h.cfg.Home, Drives: files.MountedDrives,
		Picks: h.db, Folders: layout,
		Projects: h.cfg.Projects, Trash: files.TrashDir(runtime.GOOS, h.cfg.Home),
		// An image or video an agent saved to /tmp draws in the chat like one under home.
		Temp: files.TempDirs(),
		// The environment's own plugins and pages are every project's to read and watch,
		// and so is their data, so a card can open a bucket's file in the viewer.
		ReadOnly: []files.ReadOnlyDir{
			{Path: h.cfg.Attachments, MaxBytes: agent.MaxUploadBytes},
			// The plugins folder lists too, for a plugin's Files tab; still never written.
			{Path: h.state("plugins"), MaxBytes: files.MaxFileBytes, List: true},
			{Path: h.state("plugin-data"), MaxBytes: files.MaxFileBytes},
			// Simulator screenshots and recordings, for the phone to share and cards to show.
			{Path: h.state("tmp", "screens"), MaxBytes: files.MaxFileBytes},
			{Path: h.state("cache", "thumbnails"), MaxBytes: files.MaxFileBytes},
		},
	})
	gitService := gitcore.New(projectFiles)
	terminals := terminal.New(projectFiles, h.emitter, h.log)
	// The same CLI accounts the project's agents get; the inventory opens below.
	terminals.ProjectEnv = h.projectEnv
	terminals.ShellDir = h.state("shell")
	h.onClose(terminals.Shutdown)
	envSources, err := envsource.Open(h.state("env-sources.json"), h.cfg.Home)
	if err != nil {
		return err
	}
	acts, err := actions.New(actions.Deps{
		Paths: projectFiles, Store: h.db, Terminals: terminals, EnvSources: envSources,
		Events: h.emitter,
		// Apps is assembled after the actions its builds run as; none ends before then.
		Ended: func(project string) { h.Services.Apps.ActionEnded(project) },
		Logs:  h.state("action-runs"), Redact: h.redact, Log: h.log,
	})
	if err != nil {
		return err
	}
	h.onClose(acts.Shutdown)
	h.watch = projectwatch.New(projectwatch.Deps{Git: gitService, Contain: projectFiles.ContainRead, Totals: h.db, Pushes: h.Pushes,
		Files: h.Services.Plugins.FilesChanged, Log: h.log,
		// Project sync is assembled after the watcher; a watch starts only once a
		// device asks, by which time it is.
		Origin: func(ctx context.Context, path string) {
			if sync := h.Services.ProjectSync; sync != nil {
				sync.RefreshOrigin(ctx, path)
			}
		}})
	gh := ghcore.New(layout, gitService, h.log)
	h.Services.GitHub = gh

	h.ChatDeps = chat.Deps{
		Self: h.devices.Identity().ID, ModelLabel: h.Services.AgentCatalog.ModelLabel, Cache: h.db, Sender: h.mgr, Sync: h.syncer,
		Transcripts: h.sessions, Files: projectFiles, Log: h.log, Redact: h.redact,
		Worktrees: gitService, WorktreesDir: layout.Worktrees(),
		Locate: projectFiles.LocateExact, Thumbnails: thumbnail.New(h.state("cache", "thumbnails"), h.log).Paths,
	}
	chats, err := chat.New(h.ChatDeps)
	if err != nil {
		return err
	}

	update := h.cfg.Update
	update.Turns, update.Terminals, update.Actions = h.mgr, terminals.Running, acts.Running
	update.Live = func() bool { return h.Services.Assistants.Live() || h.Services.Screens.Recording() }

	schedules, err := schedule.New(schedule.Deps{
		Self: h.devices.Identity().ID, Store: h.db, Chats: chats, Files: projectFiles, Agents: h.agents.Kinds(),
		Events: h.emitter, Log: h.log,
	})
	if err != nil {
		return err
	}

	reminders, err := reminder.Open(reminder.Deps{
		Store: h.db, Alert: h.remind, Log: h.log,
	})
	if err != nil {
		return err
	}

	staged, err := uploads.Open(h.state("uploads"), h.log)
	if err != nil {
		return err
	}
	h.onClose(staged.Close)

	s := &h.Services
	s.Chats = chats
	s.Schedules = schedules
	s.Reminders = reminders
	s.Uploads = staged
	s.Files = projectFiles
	s.SwiftPreview = swiftpreview.New(projectFiles, swiftpreview.System())
	// Every CLI in one inventory, in the order the Environment screen shows
	// them: source control, then agents. Phones hear when a sign-in ends or
	// an install outlives its call.
	s.Tools = clitool.NewInventory(func() { s.Setup.Changed() }, h.log)
	s.Tools.LooksForUpdates = h.looksForUpdates
	s.Setup = hostsetup.NewKeeper(h.ctx, hostsetup.Sources{
		Host: h.info, GitHub: s.GitHub, Tools: s.Tools, Catalog: s.AgentCatalog, Options: s.Options,
	}, func(setup hostsetup.Setup) { h.emitter.All(setup) })
	s.Tools.KeyDir = h.state("agent-keys")
	h.onClose(s.Tools.Close)
	if err := s.Tools.OpenAccounts(h.state("cli-accounts.json")); err != nil {
		return fmt.Errorf("open CLI accounts: %w", err)
	}
	s.Tools.SendTo(h.emitter)
	s.Tools.Tools = append([]clitool.Tool{gh.Tool()}, h.agents.Tools()...)
	// After the Go tools, so a declared CLI never takes one's kind.
	for _, d := range clitool.DeclaredCLIs {
		if _, taken := s.Tools.Lookup(d.Kind); !taken {
			s.Tools.Tools = append(s.Tools.Tools, d.Tool())
		}
	}
	s.Projects = project.New(projectFiles, h.db)
	s.ProjectSync = projectsync.New(projectFiles, h.db, s.Projects, h.cfg.Home, h.projectsChanged, h.log)
	// Every commit that moves a chat row reaches the devices, and may move its
	// project's activity, which projectsync re-reads a settle later. Earlier
	// writes (the queue restored at start) had no device to reach yet.
	h.db.Notify(func(c store.Change) {
		if c.Switched != "" {
			h.live.Rebind(c.Switched)
		}
		h.announcer.Announce(c)
		s.ProjectSync.Nudge()
		if h.activities != nil {
			h.activities.Changed(c)
		}
	})
	s.Git, s.Watch = gitService, h.watch
	s.Terminals = terminals
	s.Actions = acts
	if s.Apps, err = apps.New(apps.System(apps.Deps{
		Paths: projectFiles, Actions: acts, Store: h.db, Events: h.emitter, Screens: s.Screens, Files: gitService.Files,
		Steps: h.state("app-builds"), Packages: h.state("app-packages"), Log: h.log,
	})); err != nil {
		return err
	}
	if s.Hints, err = hints.New(hints.Deps{Paths: projectFiles, Actions: acts, Ports: ports.DevServers}); err != nil {
		return err
	}
	s.Updates = hostupdate.New(update)
	s.EnvSources = envSources
	s.Connect = connect.New(connect.Deps{
		Sources: envSources, PluginDir: s.Plugins.Dir, SharedEnv: filepath.Join(h.state("plugins"), ".env"),
		Contain: projectFiles.Contain, Home: h.cfg.Home, Ignored: gitService.Ignored, MCP: h.mcps, CLIs: s.Tools,
		Events: h.emitter, Now: time.Now, Redact: h.redact, Log: h.log,
	})
	s.Tools.OnLoginEnd(s.Connect.CLIEnded)
	s.Home = h.cfg.Home
	return nil
}

// openTransports builds the router and the ways a device reaches it: the
// loopback server, which the routes (serveRoutes) share, and, when it is set,
// the push service.
func (h *Host) openTransports() error {
	var err error
	h.Router, err = registry.New(h.Services)
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	api.New(h.Router, h.devices.Identity().ID).Register(mux)
	h.srv, err = wsserver.New(wsserver.Config{
		Port: h.cfg.Port, Token: h.cfg.Token, ServerID: h.cfg.ServerID, Mux: mux,
		Devices: h.devices, Router: h.Router, Pushes: h.Pushes, OnDisconnect: h.disconnected, Log: h.log,
		HostInfo: func() handshake.HostInfo {
			return handshake.HostInfo{HostName: h.info.Name(), DefaultName: h.cfg.Label, Capabilities: h.info.ReadyCapabilities()}
		},
		Pairing:    h.pairer.Accepting,
		Parked:     h.pairer.Parked,
		SelfAuthed: map[string]http.Handler{repogomcp.Path: h.tools},
		Stream:     screensrpc.Deps{Screens: h.Services.Screens, PhoneName: h.phoneName}.Stream,
	})
	if err != nil {
		return err
	}
	// The device that started an assistant held at a usage limit says whether it goes on.
	h.Services.Assistants.OnUsagePause(h.askUsagePause)
	if h.cfg.PushURL != "" {
		return h.openPushes()
	}
	return nil
}

// openPushes sends through the push service, relay or not.
func (h *Host) openPushes() error {
	service, err := pushservice.NewClient(h.cfg.PushURL, h.devices.Identity())
	if err != nil {
		return err
	}
	h.pushes = push.While(func() bool { return h.Services.Options.On(hostoptions.KeyNotifications) }, push.Logged(service, h.log))
	h.alerts = push.New(h.devices, h.pushes, h.log)
	// The device that started a voice assistant hears that it stopped as it left.
	h.Services.Assistants.OnOwnerLeft(func(l assistants.Left) {
		h.alerts.AssistantStopped(h.ctx, device.ID(l.Device), l.Assistant, l.Session)
	})
	h.activities = liveactivity.New(h.db, h.devices, h.pushes, h.log)
	return nil
}

// usagePauseWait is how long a held assistant waits for its device's answer.
const usagePauseWait = 10 * time.Minute

// askUsagePause asks the one device whether its assistant goes on past a
// usage limit; anything but its Continue leaves the assistant held.
func (h *Host) askUsagePause(ctx context.Context, p assistants.UsagePause) bool {
	input, _ := json.Marshal(map[string]string{"status": p.Message})
	answer, err := h.Services.Approvals.Ask(ctx, approvals.Approval{
		Title: p.Assistant + " is paused. Continue?", Asker: p.Assistant, Input: input,
		Options: []approvals.Option{
			{ID: "continue", Label: "Continue"},
			{ID: "not_now", Label: "Not Now", Role: approvals.RoleCancel},
		},
		From: "assistant:" + p.Assistant, To: p.Device,
	}, usagePauseWait)
	if err != nil {
		h.log.Warn("assistants: couldn't ask about a usage pause", "err", err)
	}
	return answer.Decision == approvals.Allowed
}

// attention tells the phones' open apps, and alerts the phones when a chat
// waits on the user, messages them or ends a turn, as the app's own alert shows it.
func (h *Host) attention(at chatlive.Attention) {
	row, err := h.db.Info(store.ChatID(at.ChatID))
	// A chat another chat's agent started ends for that agent, not the user:
	// its turn's end counts as seen, which every app and push already skip. So
	// does a message it sends mid-turn.
	message := at.Kind == chatlive.AttentionMessage
	child := err == nil && row.ParentID != "" && (at.Ended() || message)
	at.Viewed = child || h.live.Viewed(store.ChatID(at.ChatID))
	if !message {
		h.announcer.Attention(at)
	}
	// The user saw it in the chat, or it isn't theirs; an approval still alerts, since work waits on it.
	if at.Viewed && at.Kind != chatlive.AttentionApproval {
		return
	}
	switch at.Kind {
	case chatlive.AttentionApproval, chatlive.AttentionMessage,
		chatlive.AttentionFinished, chatlive.AttentionFailed, chatlive.AttentionStopped:
	default:
		return
	}
	if h.alerts == nil {
		return
	}
	if err != nil {
		h.log.Warn("push: could not read the chat", "chat", at.ChatID, "err", err)
		return
	}
	// The project as every surface names it (the user's rename, else the
	// repository, else the folder); a chat outside a listed project keeps
	// its folder's name.
	project, root := "", ""
	if row.CWD != "" {
		project = filepath.Base(row.CWD)
		if p, err := h.db.Project(row.CWD); err == nil {
			project, root = cmp.Or(p.DisplayName, project), p.RootCommit
		}
	}
	// The phone that sent the turn gets the push; a turn the manager doesn't
	// know (one in the user's terminal) has none, and every phone does.
	var sender device.ID
	if h.mgr != nil {
		if turn, err := h.mgr.Status(at.TurnID); err == nil {
			sender = turn.Device
		}
	}
	if message || at.Kind == chatlive.AttentionApproval {
		about := push.NeedsYou{
			ChatID: at.ChatID, Agent: row.Agent, Project: project, CWD: row.CWD, RootCommit: root, Sender: sender,
			Prompt: row.LastUserMessagePreview, Title: row.Title, Ask: at.Summary,
		}
		if message {
			go h.alerts.Messaged(h.ctx, about)
			return
		}
		about.Ask, about.Question = push.AskOf(at.Approval)
		go h.alerts.NeedsYouAlert(h.ctx, about)
		return
	}
	end := push.TurnEnd{
		ChatID: at.ChatID, Agent: row.Agent, Project: project, CWD: row.CWD, RootCommit: root, Sender: sender, Kind: at.Kind,
		Prompt: row.LastUserMessagePreview, Title: row.Title, Summary: at.Summary, Error: at.Error,
	}
	// The alert waits for the turn's rows to be saved (turnReply).
	go func() {
		end.Reply = h.turnReply(at)
		h.alerts.TurnEnded(h.ctx, end)
	}()
}

// pushChanged has the Live Activities push again when a phone's card token
// comes or goes, as when a reinstall clears it, or it sends a new key.
func (h *Host) pushChanged(from device.ID, kind string) {
	if release.IsDev() {
		h.log.Info("push: token registered", "device", from, "kind", cmp.Or(kind, "alert"))
	}
	resealed := kind == device.PushKeyChanged
	if h.activities != nil && (resealed || kind == device.PushToStart || kind == device.PushActivity) {
		h.activities.TokensChanged()
	}
	if resealed || kind == device.PushStepsStart || kind == device.PushSteps {
		h.Services.Activities.TokensChanged()
	}
}

// disconnected stops streaming to a device until it subscribes again.
func (h *Host) disconnected(d device.ID) {
	h.live.Unsubscribe(d, "")
	h.live.Viewing(d, "")
	h.watch.Stop(d)
	h.Services.Plugins.Leave(d)
	h.emitter.LeaveAll(d)
}

// online reports whether a device has a socket open, on loopback or through the relay.
func (h *Host) online(d device.ID) bool { return h.srv.Online(d) }

// looksForUpdates is the updates option: whether the host may ask for newer
// versions and prices by itself. An update the user asks for always may.
func (h *Host) looksForUpdates() bool { return h.Services.Options.On(hostoptions.KeyUpdates) }

// batteryChanged tells every paired phone the battery moved; a low one wakes
// them. The keeper waits on it to let the lid go, so a stuck relay can't hold it.
func (h *Host) batteryChanged(b power.Battery) {
	h.emitter.All(b)
	if h.alerts != nil {
		ctx, cancel := context.WithTimeout(h.ctx, 10*time.Second)
		defer cancel()
		h.alerts.Battery(ctx, b)
	}
}

// recordHook makes a hook durable before the bridge publishes it; an error
// keeps the drop for the next drain.
func (h *Host) recordHook(n notify.Notice) error {
	err := h.syncer.ObserveHook(n)
	if err != nil {
		h.log.Error("hook ingestion failed; retaining drop for retry", "err", err)
	}
	return err
}

// plugins is what a session can do with the environment's plugins, for its prompt.
func (h *Host) plugins() clientprompt.Plugins {
	switch {
	case h.Services.Plugins.Has():
		return clientprompt.HasPlugins
	case h.Services.Plugins.On():
		return clientprompt.CanAddPlugins
	}
	return clientprompt.NoPlugins
}

// installKit gives the plugins folder this host's kit, which plugins' tests
// and editors read from node_modules.
func (h *Host) installKit(ctx context.Context) {
	if err := pluginscore.InstallKit(ctx, h.bun, h.state("plugins"), h.cfg.PluginsSDK); err != nil {
		h.log.Warn("plugins: could not install the kit", "err", err)
	}
}

// pluginsRuntime is the SDK's source on a dev host (PluginsSDK), else the
// runtime this binary carries, unpacked; "" leaves project plugins off.
func (h *Host) pluginsRuntime() string {
	if h.cfg.PluginsSDK != "" {
		return filepath.Join(h.cfg.PluginsSDK, "src", "run.ts")
	}
	runtime, err := pluginscore.Unpack(h.state("plugins-runtime"))
	if err != nil {
		h.log.Warn("plugins: could not unpack the runtime", "err", err)
	}
	return runtime
}

// projectEnv is what a process started in dir gets for its project: the
// variables picking each CLI account it chose (AWS_PROFILE, FLY_CONFIG_DIR).
func (h *Host) projectEnv(dir string) []string {
	if h.Services.Tools == nil {
		return nil
	}
	return h.Services.Tools.AccountEnv(mcp.Root(dir))
}

// phoneName is what a paired phone called itself when it paired.
func (h *Host) phoneName(id device.ID) string {
	for _, peer := range h.devices.Peers() {
		if peer.ID == id {
			return peer.Label
		}
	}
	return ""
}

// savedHostName is the name a device gave this host; "" for none, or when the
// store can't say, so a status still answers with the machine's own.
func (h *Host) savedHostName() string {
	name, err := h.db.HostName()
	if err != nil {
		h.log.Warn("host name", "err", err)
	}
	return name
}
