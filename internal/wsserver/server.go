// Package wsserver is the loopback WebSocket server. Any web page can reach
// localhost, so it checks Host, Origin, and the 0600 token.
package wsserver

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/handshake"
	"github.com/repogoapp/host/internal/hosttls"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/wirecodec"
	"github.com/repogoapp/host/internal/wsconn"
)

type Config struct {
	// Port to bind. Zero picks a free one, published in the runtime file.
	Port int

	// Shared secret from the 0600 runtime file.
	Token string

	// Identifies this runtime in the challenge a client signs. Stable across restarts.
	ServerID string

	// HostInfo must not wait for capability discovery during the handshake.
	HostInfo func() handshake.HostInfo

	// Paired devices, verified against a Hello's challenge signature.
	Devices *device.Store

	// Additional routes (the HTTP API) mounted under "/", behind the same guard.
	Mux *http.ServeMux

	// SelfAuthed are routes that authenticate their own callers, by path:
	// RepoGo's MCP server, whose callers are the agents this host spawned and
	// hold a bearer of its own, not the runtime token. Host is still checked.
	SelfAuthed map[string]http.Handler

	// Router is the host's vocabulary, on loopback and through the relay alike.
	Router *rpc.Router

	// Pushes is where a connected device is registered so unsolicited events
	// reach it over its socket.
	Pushes *emit.Mux

	// OnDisconnect runs when a device's last connection here closes.
	OnDisconnect func(device.ID)

	// Stream serves a /stream socket's media for a paired device, on every
	// remote listener (ServeRemote); nil serves no /stream.
	Stream StreamFunc

	// Pairing reports whether a pairing code is live. Only then may a device
	// this host doesn't know say hello over passthrough, to call pair.complete.
	Pairing func() bool

	// Parked is the sealed invite a phone pairing straight with this machine
	// fetches by its code's hash; nil serves none.
	Parked func(lookup string) (sealed string, ok bool)

	Log *slog.Logger
}

type Server struct {
	cfg  Config
	log  *slog.Logger
	http *http.Server

	mu sync.Mutex
	// remote is each ServeRemote running: the relay's, and the tailnet's.
	remote map[*http.Server]struct{}
	conns  map[device.ID]link
	// open is every connection past its hello, a device's superseded ones included.
	open map[link]struct{}
	// failures counts each device id's failed passthrough hellos, for the log.
	failures failures
	// calls are the ones made over /rpc lately, each taken once.
	calls madeCalls
	// audio is each Apple Watch's open sound stream.
	audio map[device.ID]*audio
}

// link is one client's open connection: a socket (conn), or an Apple Watch's
// event stream (events), which carries only pushes, or its sound (audio).
type link interface {
	emit.Transport
	who() rpc.Caller
	// passthrough reports whether it came in on a ServeRemote listener.
	passthrough() bool
	// drop closes it at once.
	drop()
}

// maxUnproven caps one listener's connections before their hello, so streams
// a stranger opens and holds can't pile up; each lasts remoteHelloTimeout.
var maxUnproven int32 = 64

// maxOpen caps one listener's sockets, counted before TLS, so a flood on the
// LAN can't hold the relay's or the tailnet's connections hostage.
var maxOpen = 256

func New(cfg Config) (*Server, error) {
	if cfg.Token == "" {
		return nil, errors.New("wsserver: token is required")
	}
	if cfg.ServerID == "" {
		return nil, errors.New("wsserver: server id is required")
	}
	if cfg.Router == nil || cfg.Devices == nil || cfg.Pushes == nil || cfg.OnDisconnect == nil || cfg.HostInfo == nil {
		return nil, errors.New("wsserver: router, devices, pushes, on-disconnect and host info are required")
	}
	s := &Server{cfg: cfg, log: cfg.Log, conns: map[device.ID]link{}, open: map[link]struct{}{}, audio: map[device.ID]*audio{}, remote: map[*http.Server]struct{}{},
		failures: failures{now: time.Now}}
	cfg.Devices.OnRevoke(s.revoked)
	return s, nil
}

// Online reports whether a device has a connection here.
func (s *Server) Online(id device.ID) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.conns[id] != nil
}

// revoked closes every connection a removed device holds; its calls end with them.
func (s *Server) revoked(r device.Revoked) {
	id := r.Device.ID
	s.mu.Lock()
	var gone []link
	for c := range s.open {
		if c.who().Device == id {
			gone = append(gone, c)
		}
	}
	s.mu.Unlock()
	for _, c := range gone {
		c.drop()
	}
}

// Listen binds and serves; the address tells a caller that passed Port 0 the
// real port to publish.
func (s *Server) Listen() (net.Addr, error) {
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", s.handleWS)
	if s.cfg.Stream != nil {
		// The desktop app's live views of this machine's screens: the same
		// hello as /ws, answered with the loopback token.
		mux.HandleFunc("/stream", s.handleLocalStream)
	}
	if s.cfg.Mux != nil {
		mux.Handle("/", s.guard(s.cfg.Mux))
	}
	for path, h := range s.cfg.SelfAuthed {
		mux.Handle(path, loopbackOnly(h))
	}
	srv, addr, err := wsconn.Listen(fmt.Sprintf("127.0.0.1:%d", s.cfg.Port), mux, s.log)
	if err != nil {
		return nil, fmt.Errorf("wsserver: listen: %w", err)
	}
	s.http = srv
	return addr, nil
}

// CloseRemote drops every passthrough socket, as after a TLS key rotation:
// each phone reconnects and meets the new key.
func (s *Server) CloseRemote() {
	s.mu.Lock()
	var remote []link
	for c := range s.open {
		if c.passthrough() {
			remote = append(remote, c)
		}
	}
	s.mu.Unlock()
	for _, c := range remote {
		c.drop()
	}
}

// ServeRemote ends pinned TLS with keys on lis, the relay's or a direct one,
// and serves /ws only to paired devices whose hello binds that session. Each
// listener has its own limits, so one flooded can't starve another. Each
// also serves /stream, a live view's media; the phone tries a direct
// listener (the tailnet's, the LAN's) first, the relay when none answers.
func (s *Server) ServeRemote(lis net.Listener, keys *tls.Config, route string) error {
	var unproven atomic.Int32
	// Shutdown ends Serve, then waits for each request to: an event stream
	// only does when told.
	stopping, stop := context.WithCancel(context.Background())
	defer stop()
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) { s.handleRemoteWS(w, r, &unproven, false) })
	mux.HandleFunc("POST /rpc", func(w http.ResponseWriter, r *http.Request) { s.handleRemoteCall(w, r, &unproven) })
	mux.HandleFunc("POST /events", func(w http.ResponseWriter, r *http.Request) { s.handleRemoteEvents(w, r, &unproven, stopping) })
	if s.cfg.Parked != nil {
		mux.HandleFunc("GET /api/pair/{lookup}", s.handleParked)
	}
	if s.cfg.Stream != nil {
		mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) { s.handleRemoteWS(w, r, &unproven, true) })
		mux.HandleFunc("POST /audio", func(w http.ResponseWriter, r *http.Request) { s.handleRemoteAudio(w, r, &unproven, stopping) })
		mux.HandleFunc("PUT /audio", s.handleRemoteMic)
	}
	sockets := &capped{Listener: freezable(lis, s.log), open: map[*cappedConn]struct{}{}}
	lis = tls.NewListener(sockets, keys)
	// Short, as the TLS handshake shares it: a phone sends its request at once.
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: remoteHelloTimeout, MaxHeaderBytes: maxRemoteHeaderBytes,
		BaseContext: func(net.Listener) context.Context {
			return context.WithValue(context.Background(), routeKey{}, route)
		},
		ConnContext: hosttls.ConnContext,
		// Between a Watch's calls; a socket has left the server's hands by then.
		IdleTimeout: time.Minute,
		ErrorLog:    slog.NewLogLogger(s.log.Handler(), slog.LevelDebug)}
	s.mu.Lock()
	s.remote[srv] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.remote, srv)
		s.mu.Unlock()
	}()
	err := srv.Serve(lis)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	// The listener was closed under it, as when the user turns its route off:
	// the phones on it go too, not only new ones.
	sockets.drop()
	return err
}

// routeKey is the route a ServeRemote listener was given, on its requests.
type routeKey struct{}

// remoteCaller is a signed-in device on a request to a ServeRemote listener.
func remoteCaller(r *http.Request, id device.ID) rpc.Caller {
	route, _ := r.Context().Value(routeKey{}).(string)
	return rpc.Caller{Device: id, Scope: rpc.ScopeRemote, Route: route}
}

// handleParked answers a phone that read code@address off this machine's
// screen, as the pair host answers one that read a code alone. The invite is
// sealed under the code, so whoever else fetches it learns nothing.
func (s *Server) handleParked(w http.ResponseWriter, r *http.Request) {
	sealed, ok := s.cfg.Parked(r.PathValue("lookup"))
	if !ok {
		http.Error(w, "used or expired", http.StatusGone)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"sealed": sealed})
}

func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	remote := make([]*http.Server, 0, len(s.remote))
	for srv := range s.remote {
		remote = append(remote, srv)
	}
	s.mu.Unlock()
	for _, srv := range remote {
		srv.Shutdown(ctx)
	}
	if s.http == nil {
		return nil
	}
	return s.http.Shutdown(ctx)
}

// handleRemoteWS is /ws over passthrough TLS. Its Host is the relay name, not
// loopback, so the loopback check is replaced by the TLS binding: the hello
// must sign this session's exporter, and the local token is never accepted.
func (s *Server) handleRemoteWS(w http.ResponseWriter, r *http.Request, unproven *atomic.Int32, stream bool) {
	if r.TLS == nil {
		http.Error(w, "TLS required", http.StatusForbidden)
		return
	}
	exporter, err := r.TLS.ExportKeyingMaterial(device.TLSExporterLabel, nil, device.TLSExporterLen)
	if err != nil {
		http.Error(w, "no TLS exporter", http.StatusForbidden)
		return
	}
	upgraded, err := upgradeHello(r)
	if err != nil {
		// Malformed, never "unknown device": the cause stays here. The
		// connection closes, so a client can't retry on it.
		s.log.Debug("wsserver: bad upgrade hello", "err", err)
		w.Header().Set("Connection", "close")
		http.Error(w, "bad hello", http.StatusBadRequest)
		return
	}
	if unproven.Add(1) > maxUnproven {
		unproven.Add(-1)
		http.Error(w, "too many connections waiting", http.StatusServiceUnavailable)
		return
	}
	var proven sync.Once
	done := func() { proven.Do(func() { unproven.Add(-1) }) }
	defer done()
	c, err := wsconn.Upgrade(w, r, websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		s.log.Warn("wsserver: remote accept failed", "err", err)
		return
	}
	c.SetReadLimit(jsonrpc.MaxMessageBytes + wirecodec.Overhead)
	conn := newConn(s, c)
	conn.bind = exporter
	conn.route = remoteCaller(r, "").Route
	conn.security = connectionSecurity(r.TLS, hosttls.CertificateKey(r.Context()))
	conn.stream = stream
	conn.helloDone = done
	conn.upgraded = upgraded
	conn.run(r.Context())
}

func connectionSecurity(state *tls.ConnectionState, certificate string) *handshake.Security {
	security := &handshake.Security{
		TLS:            strings.TrimPrefix(tls.VersionName(state.Version), "TLS "),
		Cipher:         cipherName(state.CipherSuite),
		HostIdentity:   device.Ed25519,
		TLSCertificate: certificate,
		SupportedAuth:  []string{device.Ed25519, device.P256},
	}
	if state.CurveID != 0 {
		security.KeyExchange = state.CurveID.String()
	}
	return security
}

func cipherName(suite uint16) string {
	switch suite {
	case tls.TLS_AES_128_GCM_SHA256:
		return "AES-128-GCM"
	case tls.TLS_AES_256_GCM_SHA384:
		return "AES-256-GCM"
	case tls.TLS_CHACHA20_POLY1305_SHA256:
		return "ChaCha20-Poly1305"
	}
	return tls.CipherSuiteName(suite)
}

// UpgradeHelloHeader carries a phone's hello in its upgrade request (plan 533):
// the hello's JSON in unpadded base64url, its signature over
// device.UpgradeHelloMessage bound to this TLS session.
const UpgradeHelloHeader = "RepoGo-Hello"

const (
	// maxRemoteHeaderBytes bounds a passthrough request's headers; a phone's,
	// with its hello, is well under 2 KB.
	maxRemoteHeaderBytes = 16 << 10
	// maxUpgradeHello bounds the encoded hello, checked before decoding.
	maxUpgradeHello = 4 << 10
)

// upgradeHello reads the hello a phone sent with its upgrade; nil when it
// sent none. Anything but one well-formed, bounded hello is an error.
func upgradeHello(r *http.Request) (*handshake.Hello, error) {
	values := r.Header.Values(UpgradeHelloHeader)
	switch {
	case len(values) == 0:
		return nil, nil
	case len(values) > 1:
		return nil, errors.New("more than one hello")
	case len(values[0]) > maxUpgradeHello:
		return nil, errors.New("hello too long")
	}
	raw, err := base64.RawURLEncoding.DecodeString(values[0])
	if err != nil {
		return nil, fmt.Errorf("hello encoding: %w", err)
	}
	if err := uniqueKeys(raw); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var h handshake.Hello
	if err := dec.Decode(&h); err != nil {
		return nil, fmt.Errorf("hello: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("data after the hello")
	}
	switch {
	case h.LocalToken != "", len(h.ChallengeSig) == 0:
		return nil, errors.New("an upgrade hello is signed, never a token")
	case len(h.DeviceID) > 128, len(h.PublicKey) > 128, len(h.ChallengeSig) > 128,
		len(h.Role) > 32, len(h.Platform) > 32, len(h.Label) > 256:
		return nil, errors.New("hello field too long")
	}
	return &h, nil
}

// uniqueKeys refuses a JSON object that names a field twice: Go keeps the
// last, another reader might keep the first.
func uniqueKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return errors.New("hello is not an object")
	}
	seen := map[string]bool{}
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		key, _ := t.(string)
		if seen[key] {
			return errors.New("hello names a field twice")
		}
		seen[key] = true
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) handleWS(w http.ResponseWriter, r *http.Request) {
	if c := s.acceptLocal(w, r); c != nil {
		newConn(s, c).run(r.Context())
	}
}

// handleLocalStream is /stream on loopback: one media stream for a client on
// this machine, after the same hello as /ws.
func (s *Server) handleLocalStream(w http.ResponseWriter, r *http.Request) {
	if c := s.acceptLocal(w, r); c != nil {
		conn := newConn(s, c)
		conn.stream = true
		conn.run(r.Context())
	}
}

// acceptLocal upgrades a loopback request; nil when it was refused.
func (s *Server) acceptLocal(w http.ResponseWriter, r *http.Request) *wsconn.Conn {
	if !isLoopbackHost(r.Host) {
		http.Error(w, "forbidden host", http.StatusForbidden)
		return nil
	}

	// Origin only stops a browser from silently upgrading; a native client sends none.
	c, err := wsconn.Upgrade(w, r, websocket.AcceptOptions{
		OriginPatterns:  []string{"localhost:*", "127.0.0.1:*", "[::1]:*"},
		CompressionMode: websocket.CompressionDisabled,
	})
	if err != nil {
		s.log.Warn("wsserver: accept failed", "err", err)
		return nil
	}
	c.SetReadLimit(jsonrpc.MaxMessageBytes + wirecodec.Overhead)
	return c
}

// attach makes c the device's current connection and routes its pushes here. It
// reports false for a device removed after its hello, which revoked missed.
func (s *Server) attach(c link) bool {
	id := c.who().Device
	s.mu.Lock()
	s.conns[id] = c
	s.open[c] = struct{}{}
	s.mu.Unlock()
	s.cfg.Pushes.Attach(id, c)
	if c.who().Scope != rpc.ScopeRemote {
		return true
	}
	_, err := s.cfg.Devices.Peer(id)
	return err == nil
}

// detach ignores a connection that closes after its successor attached, so the
// successor keeps its route and subscriptions.
func (s *Server) detach(c link) {
	id := c.who().Device
	s.cfg.Pushes.Detach(id, c)
	s.mu.Lock()
	delete(s.open, c)
	last := s.conns[id] == c
	if last {
		delete(s.conns, id)
	}
	s.mu.Unlock()
	if last {
		s.cfg.OnDisconnect(id)
	}
}

// isLoopbackHost matches on the name, not the resolved address: DNS rebinding
// works precisely because a hostile name does resolve to 127.0.0.1.
func isLoopbackHost(host string) bool {
	h, _, err := net.SplitHostPort(host)
	if err != nil {
		h = host
	}
	h = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
	switch strings.ToLower(h) {
	case "localhost", "127.0.0.1", "::1":
		return true
	}
	return false
}

// admitsStranger lets a device this host doesn't know through a passthrough
// hello while a pairing code is live: its key must sign the bound challenge
// and hash to its id, as a paired device's must.
func (s *Server) admitsStranger(h handshake.Hello, signed []byte) bool {
	return s.strangerSigned(device.ID(h.DeviceID), h.PublicKey, signed, h.ChallengeSig)
}

func (s *Server) strangerSigned(id device.ID, key, signed, sig []byte) bool {
	if s.cfg.Pairing == nil || !s.cfg.Pairing() {
		return false
	}
	if _, err := s.cfg.Devices.Peer(id); err == nil {
		return false
	}
	return device.ValidPhoneKey(key) && device.IDFor(key) == id && device.VerifyPhone(key, signed, sig)
}

func (s *Server) tokenValid(got string) bool {
	return subtle.ConstantTimeCompare([]byte(got), []byte(s.cfg.Token)) == 1
}

// loopbackOnly is guard without the token, for a route that checks its own.
func loopbackOnly(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// guard applies the WebSocket handshake's two checks to plain HTTP: loopback
// Host, and the token a web page cannot read.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(r.Host) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if !s.tokenExempt(r.URL.Path) && !s.tokenValid(requestToken(r)) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// tokenExempt is a method a joining device may reach without the token, as
// /v1/rpc/<family>/<method>: the router says which, guarded by the pairing code.
func (s *Server) tokenExempt(path string) bool {
	name, ok := strings.CutPrefix(path, "/v1/rpc/")
	return ok && s.cfg.Router.Unpaired(strings.ReplaceAll(name, "/", "."))
}

func requestToken(r *http.Request) string {
	return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
}

// errNotPaired refuses a key this host doesn't hold. The phone trusts it only
// inside TLS pinned to this host, so the relay can't forge it.
var errNotPaired = &jsonrpc.Error{Code: jsonrpc.CodeNotPaired, Message: "this device is not paired with the host"}

// authenticate accepts exactly one proof per connection and returns it as the
// scope: a signature is the only way to assert a paired device, the token
// pins the session to a local identity.
func (s *Server) authenticate(h *handshake.Hello, signed []byte) (rpc.Scope, error) {
	// Checked first so a client that can sign is never downgraded to token trust.
	if len(h.ChallengeSig) > 0 {
		if err := s.cfg.Devices.Verify(device.ID(h.DeviceID), signed, h.ChallengeSig); err != nil {
			// One answer for every cause, so a caller can't tell a paired id
			// from an unknown one; the cause is only logged.
			return rpc.ScopeRemote, fmt.Errorf("device auth: %v: %w", err, errNotPaired)
		}
		// A signature never grants local scope, even from a device on this machine.
		return rpc.ScopeRemote, nil
	}

	// No signature: a same-machine client, which may not claim a paired identity.
	if !s.tokenValid(h.LocalToken) {
		return rpc.ScopeRemote, errors.New("invalid local token")
	}
	if _, err := s.cfg.Devices.Peer(device.ID(h.DeviceID)); err == nil {
		return rpc.ScopeRemote, errors.New("paired devices must authenticate by signature, not by token")
	}
	return rpc.ScopeLocal, nil
}

// capped closes connections past its capacity as they are accepted, before
// any TLS work, and frees a place when one closes.
type capped struct {
	net.Listener

	mu   sync.Mutex
	open map[*cappedConn]struct{}
}

func (l *capped) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		conn := &cappedConn{Conn: c, from: l}
		if l.admit(conn) {
			return conn, nil
		}
		c.Close()
	}
}

func (l *capped) admit(c *cappedConn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.open) >= maxOpen {
		return false
	}
	l.open[c] = struct{}{}
	return true
}

// drop closes every connection still open.
func (l *capped) drop() {
	l.mu.Lock()
	open := slices.Collect(maps.Keys(l.open))
	l.mu.Unlock()
	for _, c := range open {
		c.Close()
	}
}

type cappedConn struct {
	net.Conn
	from *capped
}

func (c *cappedConn) Close() error {
	c.from.mu.Lock()
	delete(c.from.open, c)
	c.from.mu.Unlock()
	return c.Conn.Close()
}
