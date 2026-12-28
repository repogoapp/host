// Package passthrough is the relay phones reach hosts through: phones open TLS
// to a host through it, and it only pipes bytes. It reads the ClientHello's
// server name to pick the host and never holds a key for that TLS. Hosts also
// send their pushes on their link, since the relay holds the APNs key.
package passthrough

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/pushgate"
	"github.com/repogoapp/host/internal/randhex"
)

// Relay routes a phone's TLS stream to the host its server name names:
// "<host id>" and one of Suffixes. The relay's own name, LinkName, ends TLS here instead,
// for hosts holding their link and answering dial notices.
type Relay struct {
	Suffixes []string
	LinkName string
	LinkTLS  *tls.Config

	// ProxyProtocol reads a PROXY v1 line first, for the caller's address
	// behind Fly's proxy; per-address limits need it.
	ProxyProtocol bool
	// MaxPerIP caps one address's open connections, an IPv6 /64 counting as
	// one address; zero means no cap.
	MaxPerIP int
	// MaxWaitingPerHost caps the phone streams waiting on one host's dial-back,
	// since each costs that host a dial; a stream stops counting once the host
	// answers, so held streams can't fill it. Zero means no cap.
	MaxWaitingPerHost int
	// DialTimeout bounds how long a phone waits for its host to dial back.
	DialTimeout time.Duration
	// PingInterval spaces the pings on a host's link: they keep idle paths
	// open and let the host notice a dead relay. Zero sends none.
	PingInterval time.Duration
	// Push answers the push lines hosts send on their link; nil refuses them.
	Push *pushgate.Gate
	// Limits meter each host's phone streams: speed, a daily allowance and
	// an idle timeout. The zero value meters nothing.
	Limits Limits
	// EarlyHello sends the phone's ClientHello along with a claimed spare's
	// "ok", rather than after its "ready": one round trip to the host less.
	EarlyHello bool

	Log *slog.Logger

	mu      sync.Mutex
	links   map[device.ID]*link
	pending map[string]chan *replayConn
	perIP   map[string]int
	// sparesPerIP counts the spare streams held from each address, which
	// perIP leaves out.
	sparesPerIP map[string]int
	waiting     map[device.ID]int
	meters      map[device.ID]*meter

	// clock and sleep stand in for time.Now and time.Sleep in tests.
	clock func() time.Time
	sleep func(time.Duration)
}

type link struct {
	mu    sync.Mutex
	conn  net.Conn
	enc   *json.Encoder
	pings int

	// spareKey is the secret the relay handed this link, which the host's
	// spare streams present; spares are those streams, guarded by Relay.mu.
	// gone closes when the link drops, taking its spares with it.
	spareKey string
	spares   []*spare
	gone     chan struct{}
}

// spare is a stream the host opened ahead of a phone, so a phone that
// arrives is spliced to it at once instead of waiting on a dial-back.
type spare struct {
	claim chan claim
}

// claim is a phone taking a spare: the bytes to send with the "ok", none
// without Relay.EarlyHello, and the channel the spare answers on.
type claim struct {
	hello  []byte
	answer chan claimed
}

// claimed is a spare's answer: the stream, or none, and whether it went
// unanswered rather than closed.
type claimed struct {
	stream *replayConn
	silent bool
}

// linkWriteTimeout bounds one write to a host, so a host that stops reading
// fails its link rather than holding every writer behind it.
const linkWriteTimeout = 10 * time.Second

// send writes one line to the host; pings, dial notices and push replies take turns.
func (l *link) send(line relayLine) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.conn.SetWriteDeadline(time.Now().Add(linkWriteTimeout))
	defer l.conn.SetWriteDeadline(time.Time{})
	err := l.enc.Encode(line)
	if err != nil {
		l.conn.Close()
	}
	return err
}

// Control lines are newline-delimited JSON inside the link TLS.
type hostLine struct {
	Op        string `json:"op"`
	Token     string `json:"token,omitempty"`
	DeviceID  string `json:"device_id,omitempty"`
	PublicKey []byte `json:"public_key,omitempty"`
	Signature []byte `json:"signature,omitempty"`
	// ID and Push are a push request, op "push"; the reply carries the same ID.
	ID   uint64                `json:"id,omitempty"`
	Push *pushgate.PushRequest `json:"push,omitempty"`
}

type relayLine struct {
	Nonce    []byte `json:"nonce,omitempty"`
	ServerID string `json:"server_id,omitempty"`
	WallMS   uint64 `json:"wall_ms,omitempty"`
	Dial     string `json:"dial,omitempty"`
	OK       bool   `json:"ok,omitempty"`
	Ping     bool   `json:"ping,omitempty"`
	// SpareKey, on the link's OK, lets the host hold spare streams here.
	// A relay without spares sends none, and its hosts only dial back.
	SpareKey string `json:"spare_key,omitempty"`
	Error    string `json:"error,omitempty"`
	// ID answers the push request with that ID; Code is its JSON-RPC error code.
	ID   uint64 `json:"id,omitempty"`
	Code int    `json:"code,omitempty"`
}

const (
	// maxSpares bounds the spare streams one host holds here.
	maxSpares = 4
	// spareReadyTimeout bounds the wait for a claimed spare's ready line. A
	// spare that misses it means the host is likely asleep or gone, so the
	// phone skips the rest and dials back rather than waiting on each.
	spareReadyTimeout = time.Second
	// maxPushes bounds one link's push requests in flight.
	maxPushes = 16
	// pushTimeout bounds one push request, APNs included.
	pushTimeout = 10 * time.Second
)

var errPeeked = errors.New("passthrough: client hello read")

// Serve accepts connections until ctx ends or lis fails.
func (r *Relay) Serve(ctx context.Context, lis net.Listener) error {
	go func() { <-ctx.Done(); lis.Close() }()
	for {
		c, err := lis.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go r.handle(ctx, c)
	}
}

// Linked reports whether a host holds a link here.
func (r *Relay) Linked(id device.ID) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.links[id] != nil
}

func (r *Relay) handle(ctx context.Context, c net.Conn) {
	defer c.Close()
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	reader := bufio.NewReader(c)
	addr := c.RemoteAddr().String()
	if r.ProxyProtocol {
		var err error
		if addr, err = readProxyLine(reader); err != nil {
			r.Log.Debug("passthrough: no PROXY line", "err", err)
			return
		}
	}
	ip := addressKey(hostOnly(addr))
	if !r.admit(ip) {
		r.Log.Debug("passthrough: address over its cap")
		return
	}
	defer r.release(ip)

	name, hello, err := peekServerName(reader)
	if err != nil {
		r.Log.Debug("passthrough: no client hello", "err", err)
		return
	}
	stream := &replayConn{Conn: c, r: io.MultiReader(bytes.NewReader(hello), reader)}
	if strings.EqualFold(name, r.LinkName) {
		r.serveLink(ctx, stream, ip)
		return
	}
	id, ok := r.hostNamed(name)
	if !ok {
		r.Log.Debug("passthrough: unknown server name", "name", name)
		return
	}
	r.servePhone(ctx, stream, hello, id)
}

// hostNamed is the host a server name asks for, under any of Suffixes.
func (r *Relay) hostNamed(name string) (device.ID, bool) {
	name = strings.ToLower(name)
	for _, suffix := range r.Suffixes {
		if label, ok := strings.CutSuffix(name, strings.ToLower(suffix)); ok {
			return device.ID(label), true
		}
	}
	return "", false
}

// servePhone splices the phone to one of the named host's spares, or asks the
// host to dial back. phone reads hello first, then the rest of its stream.
func (r *Relay) servePhone(ctx context.Context, phone *replayConn, hello []byte, id device.ID) {
	r.mu.Lock()
	l := r.links[id]
	r.mu.Unlock()
	if l == nil {
		// Closing is all the relay can do: it can't speak inside the phone's TLS.
		return
	}
	if r.overCap(id) {
		// Logged once when it passed the cap; refused quietly until midnight UTC.
		return
	}
	if !r.EarlyHello {
		hello = nil
	}
	if host := r.takeSpare(l, hello); host != nil {
		defer host.Close()
		// The spare already has hello, so it is skipped here and counted, as
		// the splice counts the rest. A dial-back's splice sends it instead.
		if _, err := io.CopyN(io.Discard, phone, int64(len(hello))); err != nil {
			return
		}
		wait, err := r.take(id, r.meterOf(id), len(hello))
		if err != nil {
			return
		}
		if wait > 0 {
			r.pause(wait)
		}
		phone.SetReadDeadline(time.Time{})
		r.splice(id, phone, host)
		return
	}
	token := newToken()
	ready := make(chan *replayConn, 1)
	r.mu.Lock()
	if r.MaxWaitingPerHost > 0 && r.waiting[id] >= r.MaxWaitingPerHost {
		r.mu.Unlock()
		r.Log.Debug("passthrough: host has too many streams waiting", "host", id)
		return
	}
	r.waiting[id]++
	r.pending[token] = ready
	r.mu.Unlock()
	var once sync.Once
	stopWaiting := func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.pending, token)
			if r.waiting[id]--; r.waiting[id] <= 0 {
				delete(r.waiting, id)
			}
			r.mu.Unlock()
		})
	}
	defer stopWaiting()
	if err := l.send(relayLine{Dial: token}); err != nil {
		return
	}
	select {
	case host := <-ready:
		// Answered: no longer waiting, however long the stream then lasts.
		stopWaiting()
		defer host.Close()
		phone.SetReadDeadline(time.Time{})
		r.splice(id, phone, host)
	case <-time.After(r.DialTimeout):
		r.Log.Debug("passthrough: host did not dial back", "host", id)
	case <-ctx.Done():
	}
}

// serveLink ends the relay's own TLS and reads one control line: a host
// opening its link, answering a dial notice, or offering a spare stream.
func (r *Relay) serveLink(ctx context.Context, raw net.Conn, addr string) {
	conn := tls.Server(raw, r.LinkTLS)
	if err := conn.HandshakeContext(ctx); err != nil {
		return
	}
	reader := bufio.NewReader(conn)
	enc := json.NewEncoder(conn)
	var first hostLine
	if err := readLine(reader, &first); err != nil {
		return
	}
	switch first.Op {
	case "link":
		r.holdLink(ctx, conn, reader, enc, addr)
	case "accept":
		r.mu.Lock()
		ready := r.pending[first.Token]
		delete(r.pending, first.Token)
		r.mu.Unlock()
		if ready == nil {
			enc.Encode(relayLine{Error: "no such stream"})
			return
		}
		if err := enc.Encode(relayLine{OK: true}); err != nil {
			return
		}
		conn.SetReadDeadline(time.Time{})
		done := make(chan struct{})
		ready <- &replayConn{Conn: conn, r: reader, closed: done}
		<-done
	case "spare":
		if !r.admitSpare(addr) {
			return
		}
		defer r.releaseSpare(addr)
		r.holdSpare(ctx, conn, reader, first)
	}
}

// holdSpare keeps a host's spare stream until a phone claims it, the host
// closes it, or the host's link drops. A claimed spare is sent "ok" and
// handed over once the host answers "ready", which also proves it is alive.
func (r *Relay) holdSpare(ctx context.Context, conn *tls.Conn, reader *bufio.Reader, first hostLine) {
	s := &spare{claim: make(chan claim, 1)}
	r.mu.Lock()
	l := r.links[device.ID(first.DeviceID)]
	if l == nil || subtle.ConstantTimeCompare([]byte(first.Token), []byte(l.spareKey)) != 1 || len(l.spares) >= maxSpares {
		r.mu.Unlock()
		return
	}
	l.spares = append(l.spares, s)
	r.mu.Unlock()

	conn.SetReadDeadline(time.Time{})
	// The host says nothing until claimed, so a read that returns is the
	// host closing it, or its ready line once claimed.
	heard := make(chan error, 1)
	go func() {
		_, err := reader.Peek(1)
		heard <- err
	}()
	select {
	case c := <-s.claim:
		got := r.handOver(conn, reader, heard, c.hello)
		c.answer <- got
		if got.stream != nil {
			<-got.stream.closed
		}
		return
	case <-heard:
	case <-l.gone:
	case <-ctx.Done():
	}
	if !r.dropSpare(l, s) {
		// A phone took it as it went: tell that phone to try another.
		(<-s.claim).answer <- claimed{}
	}
}

// handOver tells a claimed spare a phone is here and waits for it to answer.
// One deadline covers the whole exchange, the write and the read of a full
// ready line, so a host that answers with half a line can't hold the phone.
// hello follows the "ok" at once; nothing goes back to the phone before "ready".
func (r *Relay) handOver(conn *tls.Conn, reader *bufio.Reader, heard <-chan error, hello []byte) claimed {
	conn.SetDeadline(time.Now().Add(spareReadyTimeout))
	ok, err := json.Marshal(relayLine{OK: true})
	if err != nil {
		return claimed{}
	}
	// One write, so both leave in one packet.
	if _, err := conn.Write(append(append(ok, '\n'), hello...)); err != nil {
		return claimed{silent: errors.Is(err, os.ErrDeadlineExceeded)}
	}
	// The Peek running since the spare arrived returns with the host's
	// answer, or at the deadline.
	err = <-heard
	var ready hostLine
	if err == nil {
		err = readLine(reader, &ready)
	}
	if err != nil || ready.Op != "ready" {
		return claimed{silent: errors.Is(err, os.ErrDeadlineExceeded)}
	}
	conn.SetDeadline(time.Time{})
	return claimed{stream: &replayConn{Conn: conn, r: reader, closed: make(chan struct{})}}
}

// takeSpare claims one of the host's spares, trying the next while one turns
// out closed; nil when none is left, or one went unanswered. Each one tried is
// sent hello from its start.
func (r *Relay) takeSpare(l *link, hello []byte) *replayConn {
	for {
		r.mu.Lock()
		if len(l.spares) == 0 {
			r.mu.Unlock()
			return nil
		}
		s := l.spares[0]
		l.spares = l.spares[1:]
		r.mu.Unlock()
		answer := make(chan claimed, 1)
		s.claim <- claim{hello: hello, answer: answer}
		switch got := <-answer; {
		case got.stream != nil:
			return got.stream
		case got.silent:
			return nil
		}
	}
}

// dropSpare removes s from l's spares; false when a phone already took it.
func (r *Relay) dropSpare(l *link, s *spare) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, held := range l.spares {
		if held == s {
			l.spares = append(l.spares[:i], l.spares[i+1:]...)
			return true
		}
	}
	return false
}

// holdLink proves the host holds its identity key, then keeps the link for
// dial notices and the host's push requests until it drops.
func (r *Relay) holdLink(ctx context.Context, conn *tls.Conn, reader *bufio.Reader, enc *json.Encoder, addr string) {
	nonce := make([]byte, device.NonceLen)
	rand.Read(nonce)
	wall := uint64(time.Now().UnixMilli())
	if err := enc.Encode(relayLine{Nonce: nonce, ServerID: r.LinkName, WallMS: wall}); err != nil {
		return
	}
	var hello hostLine
	if err := readLine(reader, &hello); err != nil {
		return
	}
	id, err := verifyHost(hello, nonce, r.LinkName, wall)
	if err != nil {
		enc.Encode(relayLine{Error: err.Error()})
		return
	}
	l := &link{conn: conn, enc: enc, spareKey: newToken(), gone: make(chan struct{})}
	r.mu.Lock()
	r.links[id] = l
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		if r.links[id] == l {
			delete(r.links, id)
		}
		r.mu.Unlock()
		close(l.gone)
	}()
	if err := l.send(relayLine{OK: true, SpareKey: l.spareKey}); err != nil {
		return
	}
	conn.SetReadDeadline(time.Time{})
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	if r.PingInterval > 0 {
		stop := make(chan struct{})
		defer close(stop)
		go r.ping(l, stop)
	}
	r.readPushes(ctx, id, addr, reader, l)
}

// readPushes answers the host's push lines until the link drops. Each runs on
// its own goroutine, so a slow APNs never holds up the next. addr is the
// link's address key, for the budgets the hosts it mints share.
func (r *Relay) readPushes(ctx context.Context, id device.ID, addr string, reader *bufio.Reader, l *link) {
	var window pushgate.Window
	inFlight := make(chan struct{}, maxPushes)
	for {
		var line hostLine
		if err := readLine(reader, &line); err != nil {
			return
		}
		if line.Op != "push" || line.Push == nil {
			continue
		}
		switch {
		case r.Push == nil:
			l.send(relayLine{ID: line.ID, Code: jsonrpc.CodeUnavailable, Error: "this relay has no APNs key"})
			continue
		case !window.Allow(pushgate.HostBurst):
			l.send(relayLine{ID: line.ID, Code: jsonrpc.CodeDenied, Error: "push rate limit"})
			continue
		}
		select {
		case inFlight <- struct{}{}:
		default:
			l.send(relayLine{ID: line.ID, Code: jsonrpc.CodeUnavailable, Error: "too many pushes in flight"})
			continue
		}
		go func() {
			defer func() { <-inFlight }()
			ctx, cancel := context.WithTimeout(ctx, pushTimeout)
			defer cancel()
			reply := relayLine{ID: line.ID, OK: true}
			if err := r.Push.SendFrom(ctx, id, addr, *line.Push); err != nil {
				reply = relayLine{ID: line.ID, Code: jsonrpc.CodeInternal, Error: err.Error()}
				var rpcErr *jsonrpc.Error
				if errors.As(err, &rpcErr) {
					reply.Code, reply.Error = rpcErr.Code, rpcErr.Message
				}
				if reply.Code == jsonrpc.CodeInternal {
					r.Log.Warn("passthrough: push failed", "host", id, "err", err)
				}
			}
			l.send(reply)
		}()
	}
}

// ping writes on the link until it stops or a write fails; a failed write
// closes the link, so the read in holdLink returns and the link is dropped.
func (r *Relay) ping(l *link, stop <-chan struct{}) {
	t := time.NewTicker(r.PingInterval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			err := l.send(relayLine{Ping: true})
			l.mu.Lock()
			l.pings++
			l.mu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

func verifyHost(h hostLine, nonce []byte, serverID string, wall uint64) (device.ID, error) {
	pub := ed25519.PublicKey(h.PublicKey)
	if len(pub) != ed25519.PublicKeySize || device.IDFor(pub) != device.ID(h.DeviceID) {
		return "", errors.New("device id does not match its public key")
	}
	msg, err := device.ChallengeMessage(nonce, serverID, wall)
	if err != nil {
		return "", err
	}
	if !ed25519.Verify(pub, msg, h.Signature) {
		return "", errors.New("signature does not verify")
	}
	return device.ID(h.DeviceID), nil
}

func (r *Relay) admit(ip string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.links == nil {
		r.links = map[device.ID]*link{}
		r.pending = map[string]chan *replayConn{}
		r.perIP = map[string]int{}
		r.sparesPerIP = map[string]int{}
		r.waiting = map[device.ID]int{}
	}
	if r.MaxPerIP > 0 && r.perIP[ip] >= r.MaxPerIP {
		return false
	}
	r.perIP[ip]++
	return true
}

// admitSpare moves a connection from its address's count to the address's
// spare budget, as large as MaxPerIP: a home with several hosts would fill
// MaxPerIP with spares alone, and uncounted they'd have no cap, identities
// being free to make.
func (r *Relay) admitSpare(ip string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.MaxPerIP > 0 && r.sparesPerIP[ip] >= r.MaxPerIP {
		return false
	}
	r.sparesPerIP[ip]++
	if r.perIP[ip]--; r.perIP[ip] <= 0 {
		delete(r.perIP, ip)
	}
	return true
}

// releaseSpare moves the connection back, past any cap, for the release in
// handle to end.
func (r *Relay) releaseSpare(ip string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sparesPerIP[ip]--; r.sparesPerIP[ip] <= 0 {
		delete(r.sparesPerIP, ip)
	}
	r.perIP[ip]++
}

func (r *Relay) release(ip string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.perIP[ip]--; r.perIP[ip] <= 0 {
		delete(r.perIP, ip)
	}
}

// peekServerName reads the ClientHello and returns its server name with every
// byte read, so the stream can be replayed untouched to whoever ends the TLS.
func peekServerName(r io.Reader) (string, []byte, error) {
	var seen bytes.Buffer
	var name string
	called := false
	err := tls.Server(readOnly{io.TeeReader(r, &seen)}, &tls.Config{
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			name, called = h.ServerName, true
			return nil, errPeeked
		},
	}).Handshake()
	if !called {
		return "", nil, fmt.Errorf("passthrough: not a TLS client hello: %w", err)
	}
	if name == "" {
		return "", nil, errors.New("passthrough: client hello has no server name")
	}
	return name, seen.Bytes(), nil
}

// readLine reads one control line whole, so nothing after it is buffered away
// from the stream that follows.
func readLine(r *bufio.Reader, v any) error {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		line = append(line, chunk...)
		// Capped: the relay reads a link's first line before anyone has signed in.
		if len(line) > maxLine {
			return errLineTooLong
		}
		if err == nil {
			return json.Unmarshal(line, v)
		}
		if err != bufio.ErrBufferFull {
			return err
		}
	}
}

// maxLine bounds one control line; the largest real one, a signed hello, is
// well under 1 KB.
const maxLine = 64 << 10

var errLineTooLong = errors.New("passthrough: control line too long")

func readProxyLine(r *bufio.Reader) (string, error) {
	// Checked first, so a caller that skipped the line fails now, not at a newline.
	if head, err := r.Peek(6); err != nil || string(head) != "PROXY " {
		return "", errors.New("passthrough: no PROXY line")
	}
	// A PROXY v1 line is at most 107 bytes, well inside one buffer.
	raw, err := r.ReadSlice('\n')
	if err != nil {
		return "", err
	}
	line := string(raw)
	f := strings.Fields(line)
	if len(f) < 6 || f[0] != "PROXY" {
		// Never the line itself: it carries the caller's address.
		return "", errors.New("passthrough: bad PROXY line")
	}
	return net.JoinHostPort(f[2], f[4]), nil
}

func newToken() string {
	return randhex.New(16)
}

// addressKey is what MaxPerIP counts: the address, or an IPv6 address's /64,
// which one machine is usually handed whole.
func addressKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is6() || addr.Is4In6() {
		return ip
	}
	prefix, err := addr.Prefix(64)
	if err != nil {
		return ip
	}
	return prefix.String()
}

func hostOnly(addr string) string {
	if h, _, err := net.SplitHostPort(addr); err == nil {
		return h
	}
	return addr
}

// replayConn reads from r, which starts with bytes already taken off the
// socket, and signals closed once, when its user closes it.
type replayConn struct {
	net.Conn
	r      io.Reader
	closed chan struct{}
	once   sync.Once
}

func (c *replayConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// CloseWrite ends one direction of a splice and leaves the other running.
func (c *replayConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Close()
}

func (c *replayConn) Close() error {
	c.once.Do(func() {
		if c.closed != nil {
			close(c.closed)
		}
	})
	return c.Conn.Close()
}

// readOnly lets tls.Server parse a ClientHello it must never answer.
type readOnly struct{ r io.Reader }

func (c readOnly) Read(p []byte) (int, error)     { return c.r.Read(p) }
func (readOnly) Write(p []byte) (int, error)      { return 0, errPeeked }
func (readOnly) Close() error                     { return nil }
func (readOnly) LocalAddr() net.Addr              { return nil }
func (readOnly) RemoteAddr() net.Addr             { return nil }
func (readOnly) SetDeadline(time.Time) error      { return nil }
func (readOnly) SetReadDeadline(time.Time) error  { return nil }
func (readOnly) SetWriteDeadline(time.Time) error { return nil }
