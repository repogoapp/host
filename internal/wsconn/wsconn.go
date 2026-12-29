// Package wsconn is the WebSocket connection the host's server and the Go
// client share: a serialized writer, both sides of the handshake, and a ping
// loop for peers that vanish without a close frame.
package wsconn

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/handshake"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/wirecodec"
)

const (
	// WriteTimeout bounds how long a write may go without progress. A peer that
	// stops reading must not hold the sender's mutex forever.
	WriteTimeout = 30 * time.Second

	// maxSlow bounds what progress excuses: one message still being written, or
	// a peer heard from that answers no ping.
	maxSlow = 2 * time.Minute

	// writePart is the most of a message sent in one frame. A ping or pong
	// waits for the frame ahead of it, and the library gives a pong 5 s.
	writePart = 32 << 10

	// HandshakeTimeout bounds challenge → hello → accepted, so a peer that
	// connects and then says nothing cannot hold a slot open.
	HandshakeTimeout = 10 * time.Second
)

// Conn serializes messages but lets control frames pass between their parts.
type Conn struct {
	ws      *websocket.Conn
	writeMu sync.Mutex
	// Only upgraded server sockets split large replies and allow slow progress.
	split bool
	// Last inbound message or control frame, and last part written, in UnixNano.
	lastRead, lastPart atomic.Int64
	// WriteTimeout and maxSlow, which tests shorten.
	stall, slowest time.Duration
	// deflate is set once the handshake agreed to wirecodec framing.
	deflate atomic.Bool
}

// Deflating reports whether the handshake agreed to wirecodec framing.
func (c *Conn) Deflating() bool { return c.deflate.Load() }

func Wrap(ws *websocket.Conn) *Conn {
	return &Conn{ws: ws, stall: WriteTimeout, slowest: maxSlow}
}

// Upgrade accepts a socket whose pings and pongs count as hearing from the
// peer: while a long message is on its way they may be all it sends.
func Upgrade(w http.ResponseWriter, r *http.Request, opts websocket.AcceptOptions) (*Conn, error) {
	c := Wrap(nil)
	c.split = os.Getenv("REPOGO_WHOLE_MESSAGES") != "1"
	opts.OnPingReceived = func(context.Context, []byte) bool {
		c.lastRead.Store(time.Now().UnixNano())
		return true
	}
	opts.OnPongReceived = func(context.Context, []byte) {
		c.lastRead.Store(time.Now().UnixNano())
	}
	ws, err := websocket.Accept(w, r, &opts)
	if err != nil {
		return nil, err
	}
	c.ws = ws
	return c, nil
}

func (c *Conn) SetReadLimit(n int64) { c.ws.SetReadLimit(n) }

// Listen binds addr and serves mux in the background, adding an
// unauthenticated /healthz that reveals nothing but liveness.
func Listen(addr string, mux *http.ServeMux, log *slog.Logger) (*http.Server, net.Addr, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	// No Read/WriteTimeout: they would kill long-lived upgraded connections.
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("serve stopped", "addr", addr, "err", err)
		}
	}()
	return srv, ln.Addr(), nil
}

// Read returns the next message. Once framing is agreed a binary frame is
// decoded, and returned as the text frame it carries.
func (c *Conn) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	typ, b, err := c.ws.Read(ctx)
	if err != nil {
		return typ, b, err
	}
	c.lastRead.Store(time.Now().UnixNano())
	if typ == websocket.MessageBinary && c.deflate.Load() {
		plain, err := wirecodec.Decode(b)
		return websocket.MessageText, plain, err
	}
	return typ, b, nil
}

// SinceRead is how long ago the last frame arrived; a long time before any has.
func (c *Conn) SinceRead() time.Duration { return since(&c.lastRead) }

func since(at *atomic.Int64) time.Duration {
	n := at.Load()
	if n == 0 {
		return time.Duration(1 << 62)
	}
	return time.Since(time.Unix(0, n))
}

// ReadJSON decodes the next frame as JSON-RPC, accepting either frame type: a
// client library that only sends binary is not wrong.
func (c *Conn) ReadJSON(ctx context.Context) (*jsonrpc.Message, error) {
	_, b, err := c.Read(ctx)
	if err != nil {
		return nil, err
	}
	return jsonrpc.Decode(b)
}

// SendJSON writes a JSON-RPC message as a text frame.
func (c *Conn) SendJSON(ctx context.Context, m *jsonrpc.Message) error {
	b, err := jsonrpc.Encode(m)
	if err != nil {
		return err
	}
	return c.Write(ctx, websocket.MessageText, b)
}

// Write is the one place bytes leave: serialized and bounded by WriteTimeout.
// Once framing is agreed a text message goes as a binary wirecodec frame. A long
// text message goes in parts; a media stream's binary ones stay whole.
func (c *Conn) Write(ctx context.Context, typ websocket.MessageType, b []byte) error {
	split := typ == websocket.MessageText && c.split
	if typ == websocket.MessageText && c.deflate.Load() {
		typ, b = websocket.MessageBinary, wirecodec.Encode(b)
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if split && len(b) > writePart {
		return c.writeParts(ctx, typ, b)
	}
	ctx, cancel := context.WithTimeout(ctx, c.stall)
	defer cancel()
	return c.ws.Write(ctx, typ, b)
}

// writeParts sends one message as several frames, which any WebSocket client
// joins, so a slow link carries pings and pongs between them.
func (c *Conn) writeParts(ctx context.Context, typ websocket.MessageType, b []byte) (err error) {
	ctx, cancel := context.WithTimeout(ctx, c.slowest)
	defer cancel()
	stalled := time.AfterFunc(c.stall, cancel)
	defer stalled.Stop()
	w, err := c.ws.Writer(ctx, typ)
	if err != nil {
		return err
	}
	// The next message would be read as the rest of a half-sent one.
	defer func() {
		if err != nil {
			c.ws.CloseNow()
		}
	}()
	for part := range slices.Chunk(b, writePart) {
		if _, err := w.Write(part); err != nil {
			return err
		}
		c.lastPart.Store(time.Now().UnixNano())
		stalled.Reset(c.stall)
	}
	return w.Close()
}

func (c *Conn) Ping(ctx context.Context) error { return c.ws.Ping(ctx) }

// Close sends a normal close frame; CloseNow drops the socket without one.
func (c *Conn) Close() error { return c.ws.Close(websocket.StatusNormalClosure, "") }
func (c *Conn) CloseNow()    { c.ws.CloseNow() }

// Check vets a hello given the bytes its ChallengeSig must cover. unpaired
// reports a device let in only to pair.
type Check func(h handshake.Hello, signed []byte) (unpaired bool, err error)

// Accept runs the server side of the handshake; any failure is sent to the
// peer as a refusal.
func (c *Conn) Accept(ctx context.Context, serverID, version string, info func() handshake.HostInfo,
	check Check) (handshake.Hello, error) {
	var helloID json.RawMessage
	h, err := func() (handshake.Hello, error) {
		ctx, cancel := context.WithTimeout(ctx, HandshakeTimeout)
		defer cancel()
		nonce := make([]byte, device.NonceLen)
		if _, err := rand.Read(nonce); err != nil {
			return handshake.Hello{}, fmt.Errorf("nonce: %w", err)
		}
		wallMS := uint64(time.Now().UnixMilli())
		challenge, err := jsonrpc.Notify(handshake.MethodChallenge, handshake.Challenge{
			Nonce: nonce, ServerID: serverID, WallMS: wallMS,
		})
		if err != nil {
			return handshake.Hello{}, err
		}
		if err := c.SendJSON(ctx, challenge); err != nil {
			return handshake.Hello{}, fmt.Errorf("send challenge: %w", err)
		}
		msg, err := c.ReadJSON(ctx)
		if err != nil {
			return handshake.Hello{}, fmt.Errorf("read hello: %w", err)
		}
		if msg.Method != handshake.MethodHello {
			return handshake.Hello{}, fmt.Errorf("expected %s, got %q", handshake.MethodHello, msg.Method)
		}
		helloID = msg.ID
		var h handshake.Hello
		if err := jsonrpc.Into(msg.Params, &h); err != nil {
			return h, fmt.Errorf("hello: %w", err)
		}
		if h.DeviceID == "" || h.Role == "" {
			return h, errors.New("missing device id or role")
		}
		signed, err := device.ChallengeMessage(nonce, serverID, wallMS)
		if err != nil {
			return h, err
		}
		return h, c.answer(ctx, msg.ID, h, signed, version, info, check)
	}()
	if err != nil {
		c.refuse(ctx, helloID, err)
	}
	return h, err
}

// upgradeHelloID is the id a hello sent in the upgrade request is answered
// under, as a phone's hello request is today.
var upgradeHelloID = json.RawMessage(`"hello"`)

// AcceptUpgraded answers a hello that came in the upgrade request (plan 533):
// no challenge is sent, and the first message is the answer. signed is what
// the hello's signature covers, before check binds it to the TLS session.
// Every refusal sends one fixed message per code; the cause stays in err.
func (c *Conn) AcceptUpgraded(ctx context.Context, h handshake.Hello, signed []byte, version string,
	info func() handshake.HostInfo, check Check) error {
	ctx, cancel := context.WithTimeout(ctx, HandshakeTimeout)
	defer cancel()
	err := errors.New("missing device id or role")
	if h.DeviceID != "" && h.Role != "" {
		err = c.answer(ctx, upgradeHelloID, h, signed, version, info, check)
	}
	if err != nil {
		coded := &jsonrpc.Error{Code: jsonrpc.CodeDenied, Message: "the hello was refused"}
		errors.As(err, &coded)
		_ = c.SendJSON(ctx, jsonrpc.Fail(upgradeHelloID, coded.Code, coded.Message))
		_ = c.Close()
	}
	return err
}

// answer checks a hello and sends its acceptance under id.
func (c *Conn) answer(ctx context.Context, id json.RawMessage, h handshake.Hello, signed []byte, version string,
	info func() handshake.HostInfo, check Check) error {
	unpaired, err := check(h, signed)
	if err != nil {
		return err
	}
	// A device admitted only to pair learns the name from pair.complete, after proving the code.
	var host handshake.HostInfo
	if !unpaired {
		host = info()
	}
	accepted, err := jsonrpc.Result(id, handshake.Accepted{
		DeviceID: h.DeviceID, ServerVersion: version, Deflate: h.Deflate, Unpaired: unpaired,
		HostInfo: host,
	})
	if err != nil {
		return err
	}
	if err := c.SendJSON(ctx, accepted); err != nil {
		return err
	}
	// After the reply, which the client reads before it knows the answer.
	c.deflate.Store(h.Deflate)
	return nil
}

// Hello runs the client side of the handshake, signing the challenge with sign
// when it is set, and returns the build the server reported.
func (c *Conn) Hello(ctx context.Context, hello handshake.Hello, sign func([]byte) []byte) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, HandshakeTimeout)
	defer cancel()
	msg, err := c.ReadJSON(ctx)
	if err != nil {
		return "", fmt.Errorf("read challenge: %w", err)
	}
	if msg.Method != handshake.MethodChallenge {
		return "", fmt.Errorf("expected %s, got %q", handshake.MethodChallenge, msg.Method)
	}
	var ch handshake.Challenge
	if err := jsonrpc.Into(msg.Params, &ch); err != nil {
		return "", fmt.Errorf("challenge: %w", err)
	}
	if sign != nil {
		signed, err := device.ChallengeMessage(ch.Nonce, ch.ServerID, ch.WallMS)
		if err != nil {
			return "", fmt.Errorf("challenge: %w", err)
		}
		hello.ChallengeSig = sign(signed)
	}
	req, err := jsonrpc.Request("hello", handshake.MethodHello, hello)
	if err != nil {
		return "", err
	}
	if err := c.SendJSON(ctx, req); err != nil {
		return "", fmt.Errorf("send hello: %w", err)
	}
	reply, err := c.ReadJSON(ctx)
	if err != nil {
		return "", fmt.Errorf("read hello reply: %w", err)
	}
	if reply.Error != nil {
		return "", fmt.Errorf("refused: %w", reply.Error)
	}
	// A hello.rejected here is a refusal; without this it decodes as an empty Accepted.
	if reply.Method == handshake.MethodRejected {
		var bye handshake.Rejected
		_ = jsonrpc.Into(reply.Params, &bye)
		return "", fmt.Errorf("refused: %s (%s)", bye.Message, bye.Reason)
	}
	var accepted handshake.Accepted
	if err := jsonrpc.Into(reply.Result, &accepted); err != nil {
		return "", fmt.Errorf("hello reply: %w", err)
	}
	if accepted.DeviceID != hello.DeviceID {
		return "", fmt.Errorf("accepted as %q, not this device", accepted.DeviceID)
	}
	c.deflate.Store(hello.Deflate && accepted.Deflate)
	return accepted.ServerVersion, nil
}

// refuse fails the hello if it arrived, since a client waiting on it reads a
// notification as success; before the hello, a rejection is all there is to send.
func (c *Conn) refuse(ctx context.Context, helloID json.RawMessage, err error) {
	if helloID != nil {
		// A coded refusal sends only its own message; the cause stays in the log.
		failure := jsonrpc.Fail(helloID, jsonrpc.CodeDenied, err.Error())
		if coded := (*jsonrpc.Error)(nil); errors.As(err, &coded) {
			failure = jsonrpc.Fail(helloID, coded.Code, coded.Message)
		}
		_ = c.SendJSON(ctx, failure)
		_ = c.Close()
		return
	}
	if bye, err := jsonrpc.Notify(handshake.MethodRejected,
		handshake.Rejected{Reason: handshake.ReasonAuthFailed, Message: err.Error()}); err == nil {
		_ = c.SendJSON(ctx, bye)
	}
	_ = c.Close()
}

// Keepalive configures the ping loop.
type Keepalive struct {
	Interval time.Duration
	Timeout  time.Duration

	// Tolerance is how many consecutive misses close the connection. One
	// missed pong on a congested hotspot is a slow network, not a dead peer.
	Tolerance int

	// Confirm, when set, rechecks a miss this soon rather than a whole Interval
	// later, with ConfirmTimeout (Timeout when zero) for that ping.
	Confirm        time.Duration
	ConfirmTimeout time.Duration

	// Idle, when set, skips the ping while the peer has sent a frame within
	// Interval: a busy connection is already proven alive.
	Idle bool

	// Dead runs once, just before a peer that stopped answering is closed.
	Dead func()

	// Name prefixes log lines; Attrs identify the peer in them.
	Name  string
	Log   *slog.Logger
	Attrs []any
}

// RunKeepalive pings until ctx ends or the peer stops answering, then closes:
// an idle phone sends nothing for hours, so only an unanswered ping means death.
// It must run alongside the read loop, which is what sees the pong.
func (c *Conn) RunKeepalive(ctx context.Context, k Keepalive) {
	tolerance := max(k.Tolerance, 1)
	timer := time.NewTimer(k.Interval)
	defer timer.Stop()

	misses := 0
	answered := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		// A frame since the last ping already answers it: wait out the rest of
		// the interval from that frame instead.
		if k.Idle && misses == 0 {
			if idle := c.SinceRead(); idle < k.Interval {
				timer.Reset(k.Interval - idle)
				continue
			}
		}
		timeout := k.Timeout
		if misses > 0 && k.ConfirmTimeout > 0 {
			timeout = k.ConfirmTimeout
		}
		pingCtx, cancel := context.WithTimeout(ctx, timeout)
		err := c.ws.Ping(pingCtx)
		cancel()
		if err == nil {
			answered = time.Now()
			misses = 0
			timer.Reset(k.Interval)
			continue
		}
		if ctx.Err() != nil {
			return // the connection is closing anyway
		}
		// A delayed pong can show progress, but only a matching answer to a
		// pending ping resets the limit on how long we tolerate missed pings.
		if c.split && time.Since(answered) < c.slowest && min(c.SinceRead(), since(&c.lastPart)) < k.Interval {
			timer.Reset(timeout)
			continue
		}
		misses++
		if misses < tolerance {
			k.Log.Warn(k.Name+": ping missed", append(k.Attrs, "misses", misses, "err", err)...)
			next := k.Interval
			if k.Confirm > 0 {
				next = k.Confirm
			}
			timer.Reset(next)
			continue
		}
		// A peer that walked out of coverage never sends a close frame.
		k.Log.Warn(k.Name+": peer stopped answering pings, closing", append(k.Attrs, "err", err)...)
		if k.Dead != nil {
			k.Dead()
		}
		c.ws.CloseNow()
		return
	}
}
