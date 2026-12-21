// Package forward carries a client to dev servers on this host's loopback over
// the connection the host already holds. Pipes relay raw bytes, so pages,
// upgrades and streams all ride them; Fetch is one GET and its status.
package forward

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/repogoapp/host/internal/errkind"
)

var ErrPort = errkind.New(errkind.Invalid, "forward: port must be between 1 and 65535")

// dialTimeout bounds a loopback connect: a listener that doesn't accept in
// this long is wedged, and waiting on it only holds the caller.
const dialTimeout = 10 * time.Second

// Loopback is a client that can only reach this machine's loopback: the port
// is caller-supplied, and a client that would dial anywhere turns a proxy
// into an open one running as the user. timeout 0 is none, for streams;
// headerTimeout bounds the wait for a response's headers, 0 none.
func Loopback(timeout, headerTimeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		// Redirects are the caller's to follow: it owns the address bar.
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
				return dialLoopback(ctx, addr)
			},
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       30 * time.Second,
			ResponseHeaderTimeout: headerTimeout,
		},
	}
}

// HopByHop headers describe one connection, not the message. Transfer-Encoding
// especially: a proxied body is already decoded.
func HopByHop(name string) bool {
	switch http.CanonicalHeaderKey(name) {
	case "Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization",
		"Proxy-Connection", "Te", "Trailer", "Transfer-Encoding", "Upgrade", "Content-Length":
		return true
	}
	return false
}

// dialLoopback rewrites any destination to loopback, keeping only the port.
// Guarded here because this is the only place a redirect or header could
// produce a socket.
func dialLoopback(ctx context.Context, addr string) (net.Conn, error) {
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("forward: bad address %q: %w", addr, err)
	}
	return DialPort(ctx, port, dialTimeout)
}

// DialPort connects to port on this machine's loopback: 127.0.0.1 first, then
// [::1], since a dev server bound to "localhost" may listen on IPv6 alone
// (Vite on macOS does). An IPv4 refusal is immediate, so the fallback costs
// nothing when the server is on IPv4.
func DialPort(ctx context.Context, port string, timeout time.Duration) (net.Conn, error) {
	d := net.Dialer{Timeout: timeout}
	conn, err := d.DialContext(ctx, "tcp4", net.JoinHostPort("127.0.0.1", port))
	if err == nil || ctx.Err() != nil {
		return conn, err
	}
	if conn6, err6 := d.DialContext(ctx, "tcp6", net.JoinHostPort("::1", port)); err6 == nil {
		return conn6, nil
	}
	return nil, err
}
