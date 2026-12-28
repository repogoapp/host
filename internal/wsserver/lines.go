package wsserver

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/jsonrpc"
)

// lines is a long response to an Apple Watch, one JSON-RPC message a line.
type lines struct {
	stop context.CancelFunc

	// mu is held while a line is written, and until the opening reply is.
	mu     sync.Mutex
	w      http.ResponseWriter
	closed bool
}

func linesOn(w http.ResponseWriter, stop context.CancelFunc) lines {
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Connection", "close")
	return lines{stop: stop, w: w}
}

// push sends one notification.
func (l *lines) push(method string, params []byte) error {
	b, err := jsonrpc.Encode(&jsonrpc.Message{JSONRPC: jsonrpc.Version, Method: method, Params: params})
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.write(b)
}

// write sends one line, under mu. A failed one ends the response: the Watch
// opens another.
func (l *lines) write(line []byte) error {
	if l.closed {
		return emit.ErrNoRoute
	}
	control := http.NewResponseController(l.w)
	err := control.SetWriteDeadline(time.Now().Add(pingTimeout))
	if err == nil {
		_, err = l.w.Write(append(line, '\n'))
	}
	if err == nil {
		err = control.Flush()
	}
	if err != nil {
		l.stop()
	}
	return err
}

// keepAlive sends an empty line now and then, until ctx ends.
func (l *lines) keepAlive(ctx context.Context) {
	ping := time.NewTicker(eventsPing)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ping.C:
			l.mu.Lock()
			l.write(nil)
			l.mu.Unlock()
		}
	}
}

// close ends the writing: the response is the server's again once its
// handler returns.
func (l *lines) close() {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
}
