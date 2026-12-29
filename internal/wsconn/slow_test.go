package wsconn

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/repogoapp/host/internal/testwait"
	"github.com/repogoapp/host/internal/wirecodec"
)

// slowConn takes perChunk to send each 8 KB, and stops sending once stuck.
type slowConn struct {
	net.Conn
	perChunk time.Duration
	stuck    *atomic.Bool
	closed   chan struct{}
	gone     atomic.Bool
}

func (c *slowConn) Write(b []byte) (n int, err error) {
	for n < len(b) {
		pace := time.After(c.perChunk * time.Duration(min(len(b)-n, 8<<10)) / (8 << 10))
		if c.stuck.Load() {
			pace = nil
		}
		select {
		case <-pace:
		case <-c.closed:
			return n, net.ErrClosed
		}
		m, err := c.Conn.Write(b[n:min(n+8<<10, len(b))])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

func (c *slowConn) Close() error {
	if c.gone.CompareAndSwap(false, true) {
		close(c.closed)
	}
	return c.Conn.Close()
}

type slowListener struct {
	net.Listener
	perChunk time.Duration
	stuck    atomic.Bool
}

func (l *slowListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &slowConn{Conn: conn, perChunk: l.perChunk, stuck: &l.stuck, closed: make(chan struct{})}, nil
}

// overSlowLink connects a peer to a Conn whose link takes perChunk for each
// 8 KB. The Conn is read until it closes, which closes gone.
func overSlowLink(t *testing.T, perChunk time.Duration, tune func(*Conn), opts *websocket.DialOptions) (
	host *Conn, peer *websocket.Conn, link *slowListener, gone <-chan struct{}) {
	t.Helper()
	conns, ended := make(chan *Conn, 1), make(chan struct{})
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Upgrade(w, r, websocket.AcceptOptions{})
		if err != nil {
			return
		}
		tune(c)
		conns <- c
		defer close(ended)
		for {
			if _, _, err := c.Read(context.Background()); err != nil {
				return
			}
		}
	}))
	link = &slowListener{Listener: srv.Listener, perChunk: perChunk}
	srv.Listener = link
	srv.Start()
	t.Cleanup(srv.Close)
	peer, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http"), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { peer.CloseNow() })
	peer.SetReadLimit(-1)
	host = <-conns
	t.Cleanup(host.CloseNow)
	return host, peer, link, ended
}

func keepalive(interval, timeout time.Duration) Keepalive {
	return Keepalive{Interval: interval, Timeout: timeout, Name: "test", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

// A message that takes longer than a stalled write may, and longer than a peer
// may be silent, still arrives whole, and pings are answered along the way.
func TestALongMessageSurvivesASlowLink(t *testing.T) {
	t.Parallel()
	const stall = 400 * time.Millisecond
	// Withhold replies deliberately. A very short ping deadline can expire
	// inside the control write itself, which closes the socket in the library.
	deaf := &websocket.DialOptions{OnPingReceived: func(context.Context, []byte) bool { return false }}
	host, peer, _, gone := overSlowLink(t, 10*time.Millisecond, func(c *Conn) { c.split, c.stall = true, stall }, deaf)
	go host.RunKeepalive(t.Context(), keepalive(300*time.Millisecond, 200*time.Millisecond))

	message := strings.Repeat("0123456789abcdef", 64<<10)
	start := time.Now()
	sent := make(chan error, 1)
	go func() { sent <- host.Write(t.Context(), websocket.MessageText, []byte(message)) }()

	arrived := make(chan string, 1)
	go func() {
		_, b, _ := peer.Read(context.Background())
		arrived <- string(b)
		peer.Read(context.Background())
	}()
	testwait.For(t, "part of the message to go out", func() bool { return host.lastPart.Load() != 0 })
	asked, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := peer.Ping(asked); err != nil {
		t.Fatal("no pong: ", err)
	}
	select {
	case <-sent:
		t.Error("the pong waited for the whole message")
	default:
	}
	select {
	case got := <-arrived:
		if got != message {
			t.Errorf("%d bytes arrived of %d, or changed", len(got), len(message))
		}
	case <-gone:
		t.Fatal("the connection closed with the message still arriving")
	case <-asked.Done():
		t.Fatal("the message never arrived")
	}
	if err := <-sent; err != nil {
		t.Error(err)
	}
	if took := time.Since(start); took < 2*stall {
		t.Fatalf("the link was too fast to prove anything: %v", took)
	}
}

// A file reply is one compressed message even when it needs several frames.
func TestDeflatedReply(t *testing.T) {
	var text strings.Builder
	for i := range 30000 {
		fmt.Fprintf(&text, "row %d\n", i)
	}
	for _, whole := range []string{"0", "1"} {
		t.Run("whole="+whole, func(t *testing.T) {
			t.Setenv("REPOGO_WHOLE_MESSAGES", whole)
			host, peer, _, _ := overSlowLink(t, 0, func(c *Conn) { c.deflate.Store(true) }, nil)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			sent := make(chan error, 1)
			go func() { sent <- host.Write(ctx, websocket.MessageText, []byte(text.String())) }()
			typ, frame, err := peer.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := <-sent; err != nil {
				t.Fatal(err)
			}
			if typ != websocket.MessageBinary || len(frame) <= writePart || frame[0] != wirecodec.Deflate {
				t.Fatalf("expected a large compressed reply, got type %v, %d bytes", typ, len(frame))
			}
			if split := host.lastPart.Load() != 0; split != (whole == "0") {
				t.Fatalf("split = %v with whole messages set to %s", split, whole)
			}
			decoded, err := wirecodec.Decode(frame)
			if err != nil || string(decoded) != text.String() {
				t.Fatalf("reply changed after reassembly: %d bytes, %v", len(decoded), err)
			}
		})
	}
}

// A link that stops mid-message closes the connection: whatever came next
// would be read as the rest of that message.
func TestAStalledMessageClosesTheConnection(t *testing.T) {
	t.Parallel()
	const stall = 200 * time.Millisecond
	host, _, link, gone := overSlowLink(t, 5*time.Millisecond, func(c *Conn) { c.split, c.stall = true, stall }, nil)
	time.AfterFunc(50*time.Millisecond, func() { link.stuck.Store(true) })
	start := time.Now()
	if err := host.Write(t.Context(), websocket.MessageText, make([]byte, 1<<20)); err == nil {
		t.Fatal("a stuck link took the message")
	}
	if took := time.Since(start); took > 10*stall {
		t.Errorf("gave up after %v", took)
	}
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection stayed open")
	}
}

// Progress excuses a slow message only for so long.
func TestAMessageTooSlowIsGivenUp(t *testing.T) {
	t.Parallel()
	host, _, _, _ := overSlowLink(t, 10*time.Millisecond, func(c *Conn) { c.split, c.slowest = true, 200*time.Millisecond }, nil)
	start := time.Now()
	if err := host.Write(t.Context(), websocket.MessageText, make([]byte, 4<<20)); err == nil {
		t.Fatal("a message over the limit was sent")
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Errorf("gave up after %v", took)
	}
}

// A peer that is heard from but answers no ping is kept for a while, never for
// good; one that goes quiet is closed at the usual pace.
func TestHearingFromAPeerExcusesMissedPingsForAWhile(t *testing.T) {
	const interval, slowest = 100 * time.Millisecond, time.Second
	for _, test := range []struct {
		name         string
		talks, split bool
	}{
		{"talks", true, true},
		{"goes quiet", false, true},
		{"whole messages", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			deaf := &websocket.DialOptions{OnPingReceived: func(context.Context, []byte) bool { return false }}
			host, peer, _, gone := overSlowLink(t, 0, func(c *Conn) { c.split, c.slowest = test.split, slowest }, deaf)
			go peer.Read(context.Background())
			if err := peer.Ping(t.Context()); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			go host.RunKeepalive(t.Context(), keepalive(interval, 20*time.Millisecond))
			tick := time.NewTicker(interval / 4)
			defer tick.Stop()
			deadline := time.After(10 * slowest)
			for {
				select {
				case <-gone:
					if took := time.Since(start); (took >= slowest) != (test.talks && test.split) {
						t.Errorf("closed after %v", took)
					}
					return
				case <-tick.C:
					if test.talks {
						go peer.Ping(t.Context())
					}
				case <-deadline:
					t.Fatal("a peer that answers no ping was kept for good")
				}
			}
		})
	}
}
