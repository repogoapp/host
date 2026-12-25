// Package hostclient is the Go client `repogo watch`, the benches and the
// conformance suite drive, on loopback or over a host's pinned TLS through
// the relay.
package hostclient

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/handshake"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/wirecodec"
	"github.com/repogoapp/host/internal/wsconn"
)

const (
	dialTimeout = 15 * time.Second
	callTimeout = 30 * time.Second
)

type Config struct {
	URL      string
	Identity *device.Identity

	Role     string
	Label    string
	Platform string

	// LocalToken authenticates a same-machine caller that has no keypair. It is
	// refused over TLS, where a signature is the only proof.
	LocalToken string

	// Unsigned skips the challenge signature; a same-machine client authenticates
	// with LocalToken alone.
	Unsigned bool

	// SignAs signs with a key other than the one the hello claims, for the
	// negative case.
	SignAs *device.Identity

	// TLS dials a passthrough host (wss://) with this config, usually a pin
	// check in VerifyConnection, and binds the hello to the session's TLS
	// exporter. Unbound signs without it, for the negative case.
	TLS     *tls.Config
	Unbound bool
	// Dial replaces the TCP dial, as to reach a host by name through a relay
	// address the name does not resolve to.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// Deflate asks for compressed messages, as the phone does.
	Deflate bool
	// Stream, on a /stream URL, is the request sent after the hello; the
	// client then reads the stream with Next instead of making calls.
	Stream []byte
}

type Client struct {
	cfg  Config
	ws   *wsconn.Conn
	peer string
	bind []byte

	mu      sync.Mutex
	nextID  int
	pending map[string]chan *jsonrpc.Message
	closed  error

	// Notifications is every push the host sent: chat appends, streaming text,
	// approvals. Buffered and dropped when full — a client that stops reading
	// must not stall the connection for everything else.
	Notifications chan *jsonrpc.Message
}

// Dial connects and completes the handshake, so a returned Client is usable.
func Dial(ctx context.Context, cfg Config) (*Client, error) {
	if cfg.Identity == nil {
		return nil, errors.New("hostclient: identity is required")
	}
	if cfg.Role == "" {
		cfg.Role = handshake.RoleClient
	}

	dialCtx, cancel := context.WithTimeout(ctx, dialTimeout)
	var opts *websocket.DialOptions
	if cfg.TLS != nil {
		opts = &websocket.DialOptions{HTTPClient: &http.Client{Transport: &http.Transport{TLSClientConfig: cfg.TLS, DialContext: cfg.Dial}}}
	}
	ws, resp, err := websocket.Dial(dialCtx, cfg.URL, opts)
	cancel()
	if err != nil {
		return nil, fmt.Errorf("hostclient: dial: %w", err)
	}
	var bind []byte
	if cfg.TLS != nil {
		if resp == nil || resp.TLS == nil {
			ws.CloseNow()
			return nil, errors.New("hostclient: a TLS dial returned no TLS state")
		}
		if bind, err = resp.TLS.ExportKeyingMaterial(device.TLSExporterLabel, nil, device.TLSExporterLen); err != nil {
			ws.CloseNow()
			return nil, fmt.Errorf("hostclient: TLS exporter: %w", err)
		}
	}
	ws.SetReadLimit(jsonrpc.MaxMessageBytes + wirecodec.Overhead)

	c := &Client{
		cfg:           cfg,
		ws:            wsconn.Wrap(ws),
		bind:          bind,
		pending:       map[string]chan *jsonrpc.Message{},
		Notifications: make(chan *jsonrpc.Message, 64),
	}
	if err := c.shake(ctx); err != nil {
		ws.CloseNow()
		return nil, err
	}
	if cfg.Stream != nil {
		if err := c.ws.Write(ctx, websocket.MessageText, cfg.Stream); err != nil {
			ws.CloseNow()
			return nil, fmt.Errorf("hostclient: stream request: %w", err)
		}
		return c, nil
	}
	go c.read()
	return c, nil
}

// Send writes one text message on a /stream socket: input for the stream.
func (c *Client) Send(ctx context.Context, b []byte) error {
	return c.ws.Write(ctx, websocket.MessageText, b)
}

// Next reads a /stream socket's next message: a frame when binary, else the
// text explaining why the stream ended.
func (c *Client) Next(ctx context.Context) (binary bool, b []byte, err error) {
	typ, b, err := c.ws.Read(ctx)
	return typ == websocket.MessageBinary, b, err
}

// Deflating reports whether the host agreed to compressed messages.
func (c *Client) Deflating() bool { return c.ws.Deflating() }

// ServerVersion is the build the peer reported at handshake.
func (c *Client) ServerVersion() string { return c.peer }

func (c *Client) Close() error { return c.ws.Close() }

// Ping round-trips a WebSocket ping. A dead connection reports nothing on its
// own — an unanswered ping is the only thing that separates it from an idle one.
func (c *Client) Ping(ctx context.Context) error { return c.ws.Ping(ctx) }

// shake runs the handshake inline, before the reader goroutine starts: these
// three messages are strictly ordered and correlating them would be ceremony.
func (c *Client) shake(ctx context.Context) error {
	sign := c.cfg.Identity.Sign
	if c.cfg.SignAs != nil {
		sign = c.cfg.SignAs.Sign
	} else if c.cfg.Unsigned {
		sign = nil
	}
	if sign != nil && c.bind != nil && !c.cfg.Unbound {
		key := sign
		sign = func(msg []byte) []byte { return key(device.BindTLS(msg, c.bind)) }
	}
	version, err := c.ws.Hello(ctx, handshake.Hello{
		DeviceID:   string(c.cfg.Identity.ID),
		PublicKey:  c.cfg.Identity.Public,
		Role:       c.cfg.Role,
		Platform:   c.cfg.Platform,
		Label:      c.cfg.Label,
		LocalToken: c.cfg.LocalToken,
		Deflate:    c.cfg.Deflate,
	}, sign)
	if err != nil {
		return fmt.Errorf("hostclient: %w", err)
	}
	c.peer = version
	return nil
}

// Call issues one request and decodes the result into `into` (nil to ignore).
// A JSON-RPC error comes back as *jsonrpc.Error.
func (c *Client) Call(ctx context.Context, method string, params, into any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()

	c.mu.Lock()
	if c.closed != nil {
		err := c.closed
		c.mu.Unlock()
		return err
	}
	c.nextID++
	id := strconv.Itoa(c.nextID)
	reply := make(chan *jsonrpc.Message, 1)
	c.pending[id] = reply
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	req, err := jsonrpc.Request(id, method, params)
	if err != nil {
		return err
	}
	if err := c.send(ctx, req); err != nil {
		return err
	}

	select {
	case <-ctx.Done():
		return fmt.Errorf("hostclient: %s: %w", method, ctx.Err())
	case msg := <-reply:
		if msg.Error != nil {
			return msg.Error
		}
		if into == nil {
			return nil
		}
		return jsonrpc.Into(msg.Result, into)
	}
}

func (c *Client) read() {
	defer close(c.Notifications)
	for {
		_, b, err := c.ws.Read(context.Background())
		if err != nil {
			c.fail(err)
			return
		}
		msg, err := jsonrpc.Decode(b)
		if err != nil {
			continue
		}
		if msg.IsNotification() {
			select {
			case c.Notifications <- msg:
			default:
			}
			continue
		}

		c.mu.Lock()
		waiter := c.pending[string(trimQuotes(msg.ID))]
		c.mu.Unlock()
		deliver(waiter, msg)
	}
}

// fail wakes every in-flight call rather than leaving them to time out
// individually: a dropped connection is knowable immediately and thirty seconds
// of silence per call is the worst way to learn it.
func (c *Client) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed != nil {
		return
	}
	c.closed = fmt.Errorf("hostclient: connection closed: %w", err)
	for id, waiter := range c.pending {
		deliver(waiter, jsonrpc.Fail(nil, jsonrpc.CodeInternal, c.closed.Error()))
		delete(c.pending, id)
	}
}

// deliver hands a waiter its one reply; a duplicate, or a failure after the
// reply, finds it full and is dropped rather than block the reader.
func deliver(waiter chan *jsonrpc.Message, msg *jsonrpc.Message) {
	select {
	case waiter <- msg:
	default:
	}
}

func (c *Client) send(ctx context.Context, m *jsonrpc.Message) error {
	b, err := jsonrpc.Encode(m)
	if err != nil {
		return err
	}
	return c.ws.Write(ctx, websocket.MessageText, b)
}

// trimQuotes turns a raw JSON id back into the string we sent. Ids are opaque
// on the wire and echoed verbatim, so this is the one place that has to know
// ours are strings.
func trimQuotes(raw []byte) []byte {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		return raw[1 : len(raw)-1]
	}
	return raw
}
