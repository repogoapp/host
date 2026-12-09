package wsserver

import (
	"log/slog"
	"net"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
)

// A test hook for a phone's dead-connection recovery, off unless the host
// runs with REPOGO_TEST_FREEZE=1: SIGUSR2 then freezes every passthrough
// socket open at that moment. A frozen socket keeps reading so TCP stays
// quiet, but drops what it reads and sends nothing, as a path that died
// without a FIN looks to the phone. Sockets opened after it are untouched.
var freeze struct {
	once  sync.Once
	mu    sync.Mutex
	conns map[*freezableConn]struct{}
}

// freezable wraps lis when the hook is on, and starts its signal handler once,
// which reports each freeze to log.
func freezable(lis net.Listener, log *slog.Logger) net.Listener {
	if os.Getenv("REPOGO_TEST_FREEZE") != "1" || freezeSignal == nil {
		return lis
	}
	freeze.once.Do(func() {
		freeze.conns = map[*freezableConn]struct{}{}
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, freezeSignal)
		go func() {
			for range signals {
				freeze.mu.Lock()
				for c := range freeze.conns {
					c.frozen.Store(true)
				}
				n := len(freeze.conns)
				freeze.conns = map[*freezableConn]struct{}{}
				freeze.mu.Unlock()
				log.Warn("wsserver: test hook froze sockets", "count", n)
			}
		}()
	})
	return freezeListener{lis}
}

type freezeListener struct{ net.Listener }

func (l freezeListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	fc := &freezableConn{Conn: c}
	freeze.mu.Lock()
	freeze.conns[fc] = struct{}{}
	freeze.mu.Unlock()
	return fc, nil
}

type freezableConn struct {
	net.Conn
	frozen atomic.Bool
}

func (c *freezableConn) Read(p []byte) (int, error) {
	for {
		n, err := c.Conn.Read(p)
		if !c.frozen.Load() || err != nil {
			return n, err
		}
	}
}

func (c *freezableConn) Write(p []byte) (int, error) {
	if c.frozen.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

func (c *freezableConn) Close() error {
	freeze.mu.Lock()
	delete(freeze.conns, c)
	freeze.mu.Unlock()
	return c.Conn.Close()
}
