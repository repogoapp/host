// Package registry wires every family into one router; families never import
// each other.
package registry

import (
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"strings"

	actionscore "github.com/repogoapp/host/internal/actions"
	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agentcatalog"
	"github.com/repogoapp/host/internal/agentusage"
	approvalscore "github.com/repogoapp/host/internal/approvals"
	appscore "github.com/repogoapp/host/internal/apps"
	assistantscore "github.com/repogoapp/host/internal/assistants"
	"github.com/repogoapp/host/internal/chat"
	"github.com/repogoapp/host/internal/chatlive"
	"github.com/repogoapp/host/internal/chatwire"
	"github.com/repogoapp/host/internal/clitool"
	connectcore "github.com/repogoapp/host/internal/connect"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/envsource"
	"github.com/repogoapp/host/internal/files"
	forwardcore "github.com/repogoapp/host/internal/forward"
	gitcore "github.com/repogoapp/host/internal/git"
	ghcore "github.com/repogoapp/host/internal/github"
	"github.com/repogoapp/host/internal/hints"
	"github.com/repogoapp/host/internal/hostinfo"
	"github.com/repogoapp/host/internal/hostoptions"
	"github.com/repogoapp/host/internal/hostsetup"
	"github.com/repogoapp/host/internal/hostupdate"
	"github.com/repogoapp/host/internal/idempotency"
	mcpcore "github.com/repogoapp/host/internal/mcp"
	"github.com/repogoapp/host/internal/permissions"
	pluginscore "github.com/repogoapp/host/internal/plugins"
	projectcore "github.com/repogoapp/host/internal/project"
	"github.com/repogoapp/host/internal/projectsync"
	"github.com/repogoapp/host/internal/push"
	"github.com/repogoapp/host/internal/reminder"
	"github.com/repogoapp/host/internal/remotehost"
	"github.com/repogoapp/host/internal/repogomcp"
	"github.com/repogoapp/host/internal/rpc"
	actionsrpc "github.com/repogoapp/host/internal/rpc/actions"
	activitiesrpc "github.com/repogoapp/host/internal/rpc/activities"
	agentsrpc "github.com/repogoapp/host/internal/rpc/agents"
	approvalsrpc "github.com/repogoapp/host/internal/rpc/approvals"
	appsrpc "github.com/repogoapp/host/internal/rpc/apps"
	assistantsrpc "github.com/repogoapp/host/internal/rpc/assistants"
	browserrpc "github.com/repogoapp/host/internal/rpc/browser"
	catalogrpc "github.com/repogoapp/host/internal/rpc/catalog"
	"github.com/repogoapp/host/internal/rpc/chats"
	connectrpc "github.com/repogoapp/host/internal/rpc/connect"
	devrpc "github.com/repogoapp/host/internal/rpc/dev"
	"github.com/repogoapp/host/internal/rpc/devices"
	envrpc "github.com/repogoapp/host/internal/rpc/env"
	forwardrpc "github.com/repogoapp/host/internal/rpc/forward"
	fsrpc "github.com/repogoapp/host/internal/rpc/fs"
	gitrpc "github.com/repogoapp/host/internal/rpc/git"
	ghrpc "github.com/repogoapp/host/internal/rpc/github"
	"github.com/repogoapp/host/internal/rpc/host"
	hostsrpc "github.com/repogoapp/host/internal/rpc/hosts"
	mcprpc "github.com/repogoapp/host/internal/rpc/mcp"
	"github.com/repogoapp/host/internal/rpc/pairing"
	pluginsrpc "github.com/repogoapp/host/internal/rpc/plugins"
	portsrpc "github.com/repogoapp/host/internal/rpc/ports"
	projectsrpc "github.com/repogoapp/host/internal/rpc/projects"
	remindersrpc "github.com/repogoapp/host/internal/rpc/reminders"
	schedulesrpc "github.com/repogoapp/host/internal/rpc/schedules"
	screensrpc "github.com/repogoapp/host/internal/rpc/screens"
	shippingrpc "github.com/repogoapp/host/internal/rpc/shipping"
	terminalsrpc "github.com/repogoapp/host/internal/rpc/terminals"
	toolsrpc "github.com/repogoapp/host/internal/rpc/tools"
	tunnelsrpc "github.com/repogoapp/host/internal/rpc/tunnels"
	"github.com/repogoapp/host/internal/rpc/turns"
	uploadsrpc "github.com/repogoapp/host/internal/rpc/uploads"
	voicerpc "github.com/repogoapp/host/internal/rpc/voice"
	"github.com/repogoapp/host/internal/schedule"
	"github.com/repogoapp/host/internal/screens"
	"github.com/repogoapp/host/internal/shipping"
	"github.com/repogoapp/host/internal/stepactivity"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/swiftpreview"
	"github.com/repogoapp/host/internal/terminal"
	"github.com/repogoapp/host/internal/tunnel"
	uploadscore "github.com/repogoapp/host/internal/uploads"
)

// Config is what the host has to offer. Every field is required: New refuses
// a host built without one rather than serving a method that cannot work.
type Config struct {
	Host    *hostinfo.Service
	Devices *device.Store
	Pairer  *device.Pairer
	// Online reports whether a device holds a live channel, resolved late:
	// the transports are built after the router.
	Online func(device.ID) bool
	// PushChanged hears each token a phone registers or clears, by kind, and
	// a new push key (device.PushKeyChanged).
	PushChanged func(from device.ID, kind string)

	// Addr is the address a pairing invite advertises, resolved late.
	Addr func() string
	// DirectAddr is this machine's address on tailscale or lan, for a code
	// that pairs straight with it.
	DirectAddr func(ctx context.Context, via string) (string, error)
	// PairHost is the site pairing links open on and codes are parked at.
	PairHost string

	Runner *agent.Manager

	// Updates replaces and restarts this host.
	Updates *hostupdate.Updater
	// Permissions is the macOS permissions the host needs, for repogo permissions.
	Permissions *permissions.Service
	// TLSRotate replaces the TLS key phones pin and returns the new pin.
	TLSRotate func() (device.SignedPin, error)

	// Tools is every CLI the host installs, updates and signs in: gh and the agents.
	Tools *clitool.Inventory
	// Agents is each agent's definition, for its resume command.
	Agents agent.Providers

	// Chats is every chat workflow; Live streams one to the devices watching.
	Chats *chat.Service
	Live  *chatlive.Manager
	// Wire builds transcript rows as the phone receives them.
	Wire *chatwire.Builder

	// Forward carries a phone's localhost connections to this machine's own dev servers.
	Fetcher *forwardcore.Fetcher
	Pipes   *forwardcore.Pipes

	// Files browses the user's projects; git, terminals and actions share its containment.
	Files        *files.Service
	SwiftPreview *swiftpreview.Service
	// Watch holds one watcher per open folder for the devices watching it.
	Watch fsrpc.Watcher

	// Store is the chat cache: the chats a device copies and the project list;
	// ProjectSync keeps the project list current.
	Store       *store.Store
	ProjectSync *projectsync.Syncer

	AgentUsage   *agentusage.Service
	AgentCatalog *agentcatalog.Service
	Setup        *hostsetup.Keeper

	// Usage is the token totals the phone uploads to the leaderboard.
	Usage *shipping.Ledger

	Projects  *projectcore.Service
	Git       *gitcore.Service
	Terminals *terminal.Manager
	// Screens is the live views of this machine's simulators, emulators and display.
	Screens *screens.Manager
	Actions *actionscore.Service
	// Apps is the apps built and run here, wherever they're installed.
	Apps *appscore.Service
	// Hints is what helps a user pick a project back up: its dev servers and last actions.
	Hints *hints.Service

	// GitHub is how a project gets onto this host in the first place.
	GitHub *ghcore.Service

	// MCP is the servers this host hands its agents; Browser brokers the
	// browser actions RepoGo's own server sends the phones.
	MCP     *mcpcore.Service
	Browser *repogomcp.Browser
	// Plugins runs project plugins; off on a release, where every plugins.* call says so.
	Plugins *pluginscore.Service
	// Uploads stages the files a phone sends for a plugin call.
	Uploads *uploadscore.Store

	// EnvSources is the dotenv files bound here.
	EnvSources *envsource.Sources
	// Connect is the keys the phone puts on this environment.
	Connect *connectcore.Service

	// Home is the user's home: an environment's catalog lists from it.
	Home string

	// Tunnels serves this host's public URLs.
	Tunnels *tunnel.Service
	// Hosts is the other RepoGo hosts this one reaches over SSH.
	Hosts *remotehost.Service
	// AgentTools is RepoGo's MCP server, which runs other hosts' agents' calls.
	AgentTools *repogomcp.Server
	// MCPTokens are what apps outside RepoGo call that server with.
	MCPTokens *repogomcp.Tokens
	// Options is what the user switched on for this host, such as Connected Apps.
	Options *hostoptions.Service
	// Approvals are the questions the host asks the user on their phones.
	Approvals *approvalscore.Service
	// Assistants drives the voice assistants on this Mac, such as Skydive.
	Assistants *assistantscore.Service

	// Schedules is the prompts this host starts as new chats at set times.
	Schedules *schedule.Scheduler

	// Reminders is the one-shot alerts agents set for the user.
	Reminders *reminder.Reminders
	// Activities is the step Live Activities plugins show on the phones.
	Activities *stepactivity.Driver

	// Events and TestAlert send a phone an event or an alert by hand (dev.*);
	// the alert resolves late, with the relay.
	Events    *emit.Emitter
	TestAlert func(ctx context.Context, to device.ID, a push.TestAlert) (int, error)

	Log *slog.Logger
}

func New(cfg Config) (*rpc.Router, error) {
	if missing := unset(cfg); len(missing) > 0 {
		return nil, fmt.Errorf("registry: missing %s", strings.Join(missing, ", "))
	}

	r := rpc.New(cfg.Log)
	host.Register(r, host.Deps{Service: cfg.Host, Updates: cfg.Updates, Setup: cfg.Setup, TLSRotate: cfg.TLSRotate,
		Permissions: cfg.Permissions, Options: cfg.Options})
	turns.Register(r, turns.Deps{
		Runner: cfg.Runner, Usage: cfg.AgentUsage, TurnChats: cfg.Store,
	})
	devices.Register(r, devices.Deps{Store: cfg.Devices, Pairer: cfg.Pairer, Online: cfg.Online, PushChanged: cfg.PushChanged})
	pairing.Register(r, pairing.Deps{
		Store: cfg.Devices, Pairer: cfg.Pairer, Addr: cfg.Addr, DirectAddr: cfg.DirectAddr,
		RelayOn:  func() bool { return cfg.Options.On(hostoptions.KeyRelay) },
		PairHost: cfg.PairHost, Name: cfg.Host.Name, Log: cfg.Log,
	})
	fsrpc.Register(r, fsrpc.Deps{Files: cfg.Files, SwiftPreview: cfg.SwiftPreview, Git: cfg.Git, Watch: cfg.Watch})
	projectsrpc.Register(r, projectsrpc.Deps{
		Projects: cfg.Projects, Self: cfg.Devices.Identity().ID, Store: cfg.Store, Sync: cfg.ProjectSync, Files: cfg.Files,
		Hints: cfg.Hints,
	})
	gitrpc.Register(r, gitrpc.Deps{Git: cfg.Git})
	ghrpc.Register(r, ghrpc.Deps{GitHub: cfg.GitHub})
	toolsrpc.Register(r, toolsrpc.Deps{Tools: cfg.Tools})
	shippingrpc.Register(r, shippingrpc.Deps{
		Usage: cfg.Usage, ModelLabel: cfg.AgentCatalog.ModelLabel, Checkouts: cfg.Store.Checkouts,
		Device: func(c rpc.Caller) shipping.Device {
			// An app on this machine has no pairing to name it: it is the desktop app.
			if c.Scope == rpc.ScopeLocal {
				return shipping.Device{ID: string(c.Device), Label: "RepoGo Desktop", Platform: "desktop"}
			}
			peer, _ := cfg.Devices.Peer(c.Device)
			return shipping.Device{ID: string(c.Device), Label: peer.Label, Platform: peer.Platform}
		},
	})
	portsrpc.Register(r)
	screensrpc.Register(r, screensrpc.Deps{Screens: cfg.Screens})
	agentsrpc.Register(r, agentsrpc.Deps{
		Environment: cfg.Agents, Catalog: cfg.AgentCatalog,
	})
	catalogrpc.Register(r, catalogrpc.Deps{
		Files: cfg.Files, Home: cfg.Home, Setup: cfg.Setup.Sources,
		Plugins: cfg.Plugins, MCP: cfg.MCP, Wait: catalogrpc.Wait,
	})
	forwardrpc.Register(r, forwardrpc.Deps{Fetcher: cfg.Fetcher, Pipes: cfg.Pipes})
	terminalsrpc.Register(r, terminalsrpc.Deps{Terminals: cfg.Terminals})
	actionsrpc.Register(r, actionsrpc.Deps{Actions: cfg.Actions})
	appsrpc.Register(r, appsrpc.Deps{Apps: cfg.Apps})
	mcprpc.Register(r, mcprpc.Deps{MCP: cfg.MCP, Tokens: cfg.MCPTokens, Server: cfg.AgentTools})
	approvalsrpc.Register(r, approvalsrpc.Deps{Approvals: cfg.Approvals})
	assistantsrpc.Register(r, assistantsrpc.Deps{Assistants: cfg.Assistants})
	voicerpc.Register(r)
	browserrpc.Register(r, browserrpc.Deps{Browser: cfg.Browser})
	pluginsrpc.Register(r, pluginsrpc.Deps{Plugins: cfg.Plugins, Uploads: cfg.Uploads, MCPURL: cfg.MCPTokens.PluginURL})
	envrpc.Register(r, envrpc.Deps{Sources: cfg.EnvSources})
	connectrpc.Register(r, connectrpc.Deps{Connect: cfg.Connect})
	tunnelsrpc.Register(r, tunnelsrpc.Deps{Tunnels: cfg.Tunnels})
	hostsrpc.Register(r, hostsrpc.Deps{Hosts: cfg.Hosts, Tools: cfg.AgentTools})
	schedulesrpc.Register(r, schedulesrpc.Deps{Schedules: cfg.Schedules})
	remindersrpc.Register(r, remindersrpc.Deps{Reminders: cfg.Reminders})
	activitiesrpc.Register(r, activitiesrpc.Deps{Activities: cfg.Activities})
	uploadsrpc.Register(r, uploadsrpc.Deps{Uploads: cfg.Uploads})
	devrpc.Register(r, devrpc.Deps{Events: cfg.Events, Alert: cfg.TestAlert, Approvals: cfg.Approvals})
	chats.Register(r, chats.Deps{
		Chats: cfg.Chats, Live: cfg.Live, Agents: cfg.Agents, Wire: cfg.Wire,
		Keys: idempotency.New(cfg.Store), Turns: cfg.Runner, TurnChats: cfg.Store,
		ModelLabel: cfg.AgentCatalog.TurnModelLabel,
	})
	return r, nil
}

// unset names the fields of cfg left at their zero value.
func unset(cfg Config) []string {
	var out []string
	v := reflect.ValueOf(cfg)
	for i := range v.NumField() {
		if v.Field(i).IsZero() {
			out = append(out, v.Type().Field(i).Name)
		}
	}
	return out
}
