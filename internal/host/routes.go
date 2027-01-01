package host

import (
	"context"
	"crypto/tls"
	"net"
	"strconv"
	"time"

	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/hostinfo"
	"github.com/repogoapp/host/internal/hostoptions"
	"github.com/repogoapp/host/internal/passthrough"
)

// The ways phones reach this host: the relay, the tailnet and the local
// network. Each serves while its option is on, over the same pinned TLS.

func (h *Host) serveRoutes() {
	if h.cfg.Relay != "" {
		h.serveWhile(hostoptions.KeyRelay, h.serveRelay)
	}
	if h.cfg.DirectPort != 0 {
		h.serveWhile(hostoptions.KeyTailscale, func(ctx context.Context) {
			h.serveDirect(ctx, hostoptions.KeyTailscale, hostinfo.TailnetIP, h.info.SetTailnet)
		})
		h.serveWhile(hostoptions.KeyLAN, func(ctx context.Context) {
			h.serveDirect(ctx, hostoptions.KeyLAN, hostinfo.LANIP, h.info.SetLAN)
		})
	}
}

// serveWhile runs serve while the option key is on, ending it when the user
// turns the option off and starting it again when they turn it on.
func (h *Host) serveWhile(key string, serve func(context.Context)) {
	options := h.Services.Options
	// until waits for the option to be on, or off; false once the host stops.
	until := func(ctx context.Context, on bool) bool {
		for {
			changed := options.Next()
			if options.On(key) == on {
				return ctx.Err() == nil
			}
			select {
			case <-ctx.Done():
				return false
			case <-changed:
			}
		}
	}
	h.spawn(func(ctx context.Context) {
		for until(ctx, true) {
			serving, stop := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() {
				defer close(done)
				serve(serving)
			}()
			until(ctx, false)
			stop()
			<-done
		}
	})
}

// serveRelay holds the link to the relay and serves the phones it routes
// here until ctx ends.
func (h *Host) serveRelay(ctx context.Context) {
	relay := passthrough.Listen(ctx, &passthrough.Listener{
		RelayAddr: h.cfg.Relay,
		LinkTLS:   &tls.Config{ServerName: h.relayName(), RootCAs: h.cfg.RelayRoots, MinVersion: tls.VersionTLS13},
		Identity:  h.devices.Identity(),
		// The relay pings every 25 s; three missed is a dead link.
		IdleTimeout: 75 * time.Second,
		// Two held streams cover a phone opening its socket and a stream
		// at once; the next is dialed as each is used.
		Spares: 2,
		Log:    h.log,
	})
	defer relay.Close()
	h.relay.Store(relay)
	defer h.relay.Store(nil)
	h.log.Info("relay: serving", "relay", h.cfg.Relay, "host", string(h.devices.Identity().ID)+"."+h.relayName())
	if err := h.srv.ServeRemote(relay, h.hostTLS.Config(), hostoptions.KeyRelay); err != nil && ctx.Err() == nil {
		h.log.Warn("relay: stopped", "err", err)
	}
}

func (h *Host) relayLinked() bool {
	relay := h.relay.Load()
	return relay != nil && relay.Linked()
}

// DefaultDirectPort is where a host serves phones on Tailscale and the LAN.
// Fixed, so the address a phone saved still works after a restart.
const DefaultDirectPort = 47443

// addressCheck is how often serveDirect looks for its address to change.
const addressCheck = 15 * time.Second

// serveDirect serves phones on one address, the tailscale or the lan option's,
// following it as it changes. It binds that address alone, never every
// interface, and tells record what it serves.
func (h *Host) serveDirect(ctx context.Context, key string, address func() string, record func(ip string, port int)) {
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
		// An address it couldn't bind is tried again: another program may let go of the port.
		if now := address(); now != ip || ip != "" && lis == nil {
			stop()
			moved := now != ip
			ip = now
			if ip != "" {
				addr := net.JoinHostPort(ip, strconv.Itoa(h.cfg.DirectPort))
				l, err := net.Listen("tcp", addr)
				if err != nil {
					if moved {
						h.log.Warn(key+": listen", "addr", addr, "err", err)
					}
				} else {
					lis = l
					record(ip, h.cfg.DirectPort)
					h.log.Info(key+": serving", "addr", addr)
					go h.srv.ServeRemote(l, h.hostTLS.Config(), key)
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

// directWait is how long a code for one address waits for it to be served,
// as it's asked for just after the option is turned on.
const directWait = 5 * time.Second

// directAddress is where a phone dials this machine on via, the tailscale or
// the lan option: what a code for that route carries.
func (h *Host) directAddress(ctx context.Context, via string) (string, error) {
	address, missing := h.info.TailnetAddress, "this machine isn't serving a Tailscale address; check that Tailscale is running and signed in, and repogo logs"
	switch via {
	case hostoptions.KeyTailscale:
	case hostoptions.KeyLAN:
		address, missing = h.info.LANAddress, "this machine isn't serving a local network address; check its network, and repogo logs"
	default:
		return "", errkind.New(errkind.Invalid, "a code is for the relay, tailscale or lan")
	}
	if !h.Services.Options.On(via) {
		return "", errkind.New(errkind.Unavailable, via+" is off; turn it on with repogo network "+via+" on")
	}
	for deadline := time.Now().Add(directWait); ; {
		if at := address(); at != "" {
			return at, nil
		}
		if time.Now().After(deadline) {
			return "", errkind.New(errkind.Unavailable, missing)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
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
