package forward

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"
)

// A dev server bound to "localhost" can listen on [::1] alone; it must still
// be reachable, as the Browser opens it by port.
func TestLoopbackReachesAnIPv6OnlyServer(t *testing.T) {
	ln, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })}
	go srv.Serve(ln)
	defer srv.Close()
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)

	if c, err := net.DialTimeout("tcp4", "127.0.0.1:"+port, time.Second); err == nil {
		c.Close()
		t.Skip("something else holds the port on IPv4")
	}
	resp, err := Loopback(5*time.Second, 0).Get("http://127.0.0.1:" + port + "/")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTeapot {
		t.Fatalf("status = %d, want 418", resp.StatusCode)
	}
	conn, err := DialPort(context.Background(), port, time.Second)
	if err != nil {
		t.Fatalf("DialPort: %v", err)
	}
	conn.Close()
}
