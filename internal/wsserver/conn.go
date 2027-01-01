package wsserver

import (
	"context"
	"errors"
	"time"

	"github.com/coder/websocket"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/handshake"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/release"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/wsconn"
)

const (
	pingInterval = 20 * time.Second
	pingTimeout  = 10 * time.Second
)

// Variables, so tests can shorten them.
var (
	// remoteHelloTimeout bounds a passthrough connection's challenge and
	// hello: a phone answers at once, so a stranger can't hold one open.
	remoteHelloTimeout = 5 * time.Second
	// pairTimeout bounds an unpaired device's one pair.complete, which a real
	// phone sends the moment it connects; the code's own lifetime is separate.
	pairTimeout = 15 * time.Second
)

// conn is one client connection: handshake, then a dispatch loop.
type conn struct {
	srv *Server
	ws  *wsconn.Conn

	caller rpc.Caller
	// bind is the TLS exporter of a passthrough connection; nil on loopback.
	bind     []byte
	security *handshake.Security
	// route is the ServeRemote listener's, for caller; empty on loopback.
	route string
	// stranger is an unpaired device admitted over passthrough while a code is
	// live: it may make one Unpaired call (pair.complete), then the socket closes.
	stranger bool
	// stream is a /stream socket: after its hello it carries one media stream
	// (serveStream), never calls or pushes.
	stream bool
	// helloDone frees the place held before the hello, once it passed or
	// failed, or a stranger's pairing ended; nil on loopback.
	helloDone func()
	// upgraded is a hello that came in the upgrade request (plan 533): it is
	// answered at once, with no challenge. Nil for every other client.
	upgraded *handshake.Hello
}

func newConn(srv *Server, ws *wsconn.Conn) *conn {
	return &conn{srv: srv, ws: ws}
}

func (c *conn) who() rpc.Caller   { return c.caller }
func (c *conn) passthrough() bool { return c.bind != nil }
func (c *conn) drop()             { c.ws.CloseNow() }

func (c *conn) run(ctx context.Context) {
	defer c.ws.CloseNow()

	// A same-machine client answers the challenge with the loopback token, a
	// paired device signs it, or signed its hello into the upgrade.
	helloCtx, cancelHello := ctx, context.CancelFunc(func() {})
	if c.bind != nil {
		helloCtx, cancelHello = context.WithTimeout(ctx, remoteHelloTimeout)
	}
	h, err := c.hello(helloCtx)
	cancelHello()
	// A stranger holds its place through pairing, or one could hold many
	// sockets for pairTimeout each while counting for none.
	if c.helloDone != nil && !c.stranger {
		c.helloDone()
	}
	if err != nil {
		// Over passthrough, once per device id a minute: a run of them is noise.
		if c.bind == nil || c.srv.failures.failed(h.DeviceID) {
			c.srv.log.Warn("wsserver: handshake failed", "err", err)
		}
		return
	}
	if c.stranger {
		c.pairOnce(ctx)
		return
	}
	if c.stream {
		c.serveStream(ctx)
		return
	}
	c.srv.log.Info("wsserver: connected", "device", c.caller.Device, "label", h.Label)
	defer c.srv.log.Info("wsserver: disconnected", "device", c.caller.Device)
	// Pushes for this device go out here for as long as the socket is up.
	attached := c.srv.attach(c)
	defer c.srv.detach(c)
	if !attached {
		return
	}

	ctx, stopKeepalive := context.WithCancel(ctx)
	defer stopKeepalive()
	go c.ws.RunKeepalive(ctx, wsconn.Keepalive{
		Interval: pingInterval, Timeout: pingTimeout,
		Name: "wsserver", Log: c.srv.log, Attrs: []any{"device", c.caller.Device},
	})

	// Calls run concurrently, so a slow one never holds up
	// the next; ctx ends them when the socket goes.
	calls := rpc.NewInflight()
	for {
		msg, err := c.ws.ReadJSON(ctx)
		if err != nil {
			if !isNormalClose(err) {
				c.srv.log.Warn("wsserver: read failed", "err", err)
			}
			return
		}
		// An unknown method answers with an error, never by closing: a client
		// from a newer build calling something this one has not learned must
		// not lose its connection over it.
		if !calls.Go(func() { c.reply(ctx, c.srv.cfg.Router.Dispatch(ctx, c.caller, msg)) }) {
			c.reply(ctx, rpc.Busy(msg))
		}
	}
}

// hello authenticates the peer: a hello that came with the upgrade is answered
// at once, every other client is sent the challenge first.
func (c *conn) hello(ctx context.Context) (handshake.Hello, error) {
	if c.upgraded == nil {
		return c.ws.Accept(ctx, c.srv.cfg.ServerID, release.Version, c.hostInfo, c.check)
	}
	h := *c.upgraded
	signed, err := device.UpgradeHelloMessage(c.srv.cfg.Devices.Identity().ID, h.DeviceID, c.endpoint())
	if err != nil {
		return h, err
	}
	return h, c.ws.AcceptUpgraded(ctx, h, signed, release.Version, c.hostInfo, c.check)
}

// Both hello paths call this only after authentication. The paired key
// verified the signature, even when the hello omits its own public key.
func (c *conn) hostInfo() handshake.HostInfo {
	info := c.srv.cfg.HostInfo()
	if c.security != nil {
		if peer, err := c.srv.cfg.Devices.Peer(c.caller.Device); err == nil {
			c.security.DeviceIdentity = device.PhoneKeyAlgorithm(peer.Public)
			info.Security = c.security
		}
	}
	return info
}

// check authenticates a hello over the message its signature covers: over
// passthrough, only a signature bound to this TLS session; a stranger only
// while a pairing code is live, and never on /stream.
func (c *conn) check(h handshake.Hello, signed []byte) (bool, error) {
	if c.bind != nil {
		if len(h.ChallengeSig) == 0 || h.LocalToken != "" {
			return false, errors.New("a remote connection authenticates by a bound signature only")
		}
		signed = device.BindTLS(signed, c.bind)
		if !c.stream && c.srv.admitsStranger(h, signed) {
			c.stranger = true
			c.caller = rpc.Caller{Device: device.ID(h.DeviceID), Scope: rpc.ScopeRemote, Route: c.route}
			return true, nil
		}
	}
	scope, err := c.srv.authenticate(&h, signed)
	c.caller = rpc.Caller{Device: device.ID(h.DeviceID), Scope: scope, Route: c.route}
	return false, err
}

// endpoint is the path the connection came in on, which an upgrade hello signs.
func (c *conn) endpoint() string {
	if c.stream {
		return "/stream"
	}
	return "/ws"
}

// pairOnce serves an unpaired device's one call, which must be an Unpaired
// method; the pairing code inside it is the real guard. The device then
// reconnects as paired, so a stranger never holds a live socket here.
func (c *conn) pairOnce(ctx context.Context) {
	c.srv.log.Info("wsserver: pairing over passthrough", "device", c.caller.Device)
	read, cancel := context.WithTimeout(ctx, pairTimeout)
	msg, err := c.ws.ReadJSON(read)
	cancel()
	if err != nil {
		return
	}
	if !c.srv.cfg.Router.Unpaired(msg.Method) {
		c.reply(ctx, jsonrpc.Fail(msg.ID, jsonrpc.CodeNotPaired, errNotPaired.Message))
		return
	}
	// Only the key that signed this hello may be paired on it.
	if !pairsItself(msg, c.caller.Device) {
		c.reply(ctx, jsonrpc.Fail(msg.ID, errPairsAnother.Code, errPairsAnother.Message))
		return
	}
	c.reply(ctx, c.srv.cfg.Router.Dispatch(ctx, c.caller, msg))
	c.ws.Close()
}

func (c *conn) reply(ctx context.Context, reply *jsonrpc.Message) {
	if reply == nil {
		return
	}
	b, err := c.srv.cfg.Router.Encode(reply)
	if err == nil {
		err = c.ws.Write(ctx, websocket.MessageText, b)
	}
	if err != nil && ctx.Err() == nil {
		c.srv.log.Warn("wsserver: write failed", "err", err)
	}
}

// Send is the emit.Transport for this socket: a notification with no id. The
// context is fresh because a push is not tied to any request's lifetime;
// wsconn bounds the write itself.
func (c *conn) Send(_ device.ID, method string, payload []byte) error {
	return c.ws.SendJSON(context.Background(), &jsonrpc.Message{
		JSONRPC: jsonrpc.Version,
		Method:  method,
		Params:  payload,
	})
}

func isNormalClose(err error) bool {
	status := websocket.CloseStatus(err)
	return status == websocket.StatusNormalClosure ||
		status == websocket.StatusGoingAway ||
		errors.Is(err, context.Canceled)
}
