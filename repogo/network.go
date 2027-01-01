package main

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"github.com/repogoapp/host/internal/hostinfo"
	"github.com/repogoapp/host/internal/hostoptions"
)

const networkDetails = `  relay          Phones reach this host from anywhere through RepoGo's relay, and public
                 addresses are served. Off: the host contacts neither.
  tailscale      Phones on your tailnet connect straight to this machine.
  lan            Phones on the same Wi-Fi connect straight to this machine. On whatever
                 network it joins, a café's included, anyone there can reach the port,
                 but can't connect without pairing.
  notifications  Alerts and Live Activities, sent through RepoGo's push service.
  updates        Looks for new versions and model prices by itself.

Agents, plugins and MCP servers make their own connections, which these don't change.
`

const pairDetails = `  repogo pair              Through RepoGo's relay, from anywhere.
  repogo pair tailscale    Straight to this machine's Tailscale address.
  repogo pair lan          Straight to this machine on the local network.
`

// networkOption is one line of repogo network.
type networkOption struct {
	key, name string
	on        func(hostoptions.Options) *bool
	// note says more of one that's on; nil says nothing.
	note func(hostinfo.Status) string
}

var networkOptions = []networkOption{
	{hostoptions.KeyRelay, "Relay", func(o hostoptions.Options) *bool { return o.Relay }, func(s hostinfo.Status) string {
		if s.RelayConnected {
			return "connected"
		}
		return "not connected"
	}},
	{hostoptions.KeyTailscale, "Tailscale", func(o hostoptions.Options) *bool { return o.Tailscale }, func(s hostinfo.Status) string {
		if s.Network.Tailscale == nil {
			return "Tailscale isn't running on this machine"
		}
		return servedAt(s.Network.Tailscale.IP, s.Network.Tailscale.Port)
	}},
	{hostoptions.KeyLAN, "Local Network", func(o hostoptions.Options) *bool { return o.LAN }, func(s hostinfo.Status) string {
		if s.Network.LANIP == "" {
			return "no local network"
		}
		return servedAt(s.Network.LANIP, s.Network.LANPort)
	}},
	{hostoptions.KeyNotifications, "Notifications", func(o hostoptions.Options) *bool { return o.Notifications }, nil},
	{hostoptions.KeyUpdates, "Updates", func(o hostoptions.Options) *bool { return o.Updates }, nil},
}

// servedAt is an address phones dial; a zero port is one the host couldn't
// bind, or hasn't yet.
func servedAt(ip string, port int) string {
	if port == 0 {
		return ip + " isn't served yet; see repogo logs"
	}
	return fmt.Sprintf("%s:%d", ip, port)
}

func networkOptionOf(key string) (networkOption, bool) {
	for _, o := range networkOptions {
		if o.key == key {
			return o, true
		}
	}
	return networkOption{}, false
}

// networkCommand shows every network option, or sets one.
func networkCommand(ctx context.Context, _ *flag.FlagSet, args []string) error {
	if len(args) == 0 {
		return printNetwork(ctx)
	}
	usage := errors.New("usage: repogo network [relay|tailscale|lan|notifications|updates on|off]")
	if len(args) != 2 || args[1] != "on" && args[1] != "off" {
		return usage
	}
	if _, ok := networkOptionOf(args[0]); !ok {
		return usage
	}
	if err := setOption(ctx, args[0], args[1] == "on"); err != nil {
		return err
	}
	return printNetwork(ctx)
}

func printNetwork(ctx context.Context) error {
	noteOlderHost(ctx)
	var options hostoptions.Options
	if err := call(ctx, "host.options", nil, &options); err != nil {
		return err
	}
	var status hostinfo.Status
	if err := call(ctx, "host.status", nil, &status); err != nil {
		return err
	}
	for _, o := range networkOptions {
		state := "off"
		if *o.on(options) {
			state = "on"
			if o.note != nil {
				state += "   " + o.note(status)
			}
		}
		fmt.Printf("  %-14s %s\n", o.name, state)
	}
	return nil
}

func setOption(ctx context.Context, key string, on bool) error {
	return call(ctx, "host.options_set", map[string]any{"key": key, "value": on}, nil)
}

// offerRoute asks to turn on the route a code is wanted for when it's off: a
// phone can't pair over one that isn't served. A host too old to have options
// answers for itself when asked for the code.
func offerRoute(ctx context.Context, key string) error {
	var options hostoptions.Options
	if err := call(ctx, "host.options", nil, &options); err != nil {
		return nil
	}
	route, _ := networkOptionOf(key)
	if *route.on(options) {
		return nil
	}
	question := route.name + " is off. Turn it on?"
	if key == hostoptions.KeyLAN {
		question = "Local Network is off. While it's on, anyone on the same network can reach this machine's RepoGo port, but can't connect without pairing. Turn it on?"
	}
	if !stdin.terminal() {
		return fmt.Errorf("%s is off; turn it on with repogo network %s on", route.name, key)
	}
	if err := confirm(question, false); err != nil {
		return err
	}
	return setOption(ctx, key, true)
}
