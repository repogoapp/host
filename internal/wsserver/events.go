package wsserver

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/repogoapp/host/internal/assistants"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/rpc"
)

// openEvents is the method a POST /events body names. It is no Router method,
// so a request signed for one path does nothing on the other.
const openEvents = "events.open"

// eventsPrefix, with assistantsChanged, is what an Apple Watch is sent; the
// rest is for screens it doesn't have.
const eventsPrefix = "chats."

var assistantsChanged = assistants.Changed{}.Method()

// eventsPing is how often a quiet stream sends an empty line: the relay closes
// one with no bytes for 2 minutes. A variable, so tests can shorten it.
var eventsPing = pingInterval

// events is an Apple Watch's open POST /events: the device's pushes, one
// JSON-RPC message a line. Its calls come over /rpc.
type events struct {
	caller rpc.Caller
	lines
	// assistants holds the newest list not yet sent. Each replaces the last,
	// and its sender holds a lock a slow Watch mustn't keep.
	assistants chan []byte
}

func (e *events) who() rpc.Caller   { return e.caller }
func (e *events) passthrough() bool { return true }
func (e *events) drop()             { e.stop() }

// Send is the emit.Transport for this stream.
func (e *events) Send(_ device.ID, method string, payload []byte) error {
	switch {
	case method == assistantsChanged:
		e.queueAssistants(payload)
		return nil
	case strings.HasPrefix(method, eventsPrefix):
		return e.push(method, payload)
	}
	return nil
}

func (e *events) queueAssistants(list []byte) {
	for {
		select {
		case e.assistants <- list:
			return
		default:
		}
		select {
		case <-e.assistants:
		default:
		}
	}
}

func (e *events) sendAssistants(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case list := <-e.assistants:
			// A failed write ends the stream.
			e.push(assistantsChanged, list)
		}
	}
}

// handleRemoteEvents is POST /events over passthrough TLS, signed as a call
// is. It answers the request on the first line, once pushes reach it, and
// stays open until either side goes.
func (s *Server) handleRemoteEvents(w http.ResponseWriter, r *http.Request, unproven *atomic.Int32, stopping context.Context) {
	id, msg := s.readCall(w, r, unproven)
	if msg == nil {
		return
	}
	if msg.Method != openEvents {
		s.answer(w, jsonrpc.Fail(msg.ID, jsonrpc.CodeMethodNotFound, "this path only opens events"))
		return
	}
	opened, err := jsonrpc.Encode(&jsonrpc.Message{JSONRPC: jsonrpc.Version, ID: msg.ID, Result: []byte("{}")})
	if err != nil {
		http.Error(w, "no reply", http.StatusInternalServerError)
		return
	}
	ctx, stop := context.WithCancel(r.Context())
	defer stop()
	defer context.AfterFunc(stopping, stop)()

	e := &events{caller: rpc.Caller{Device: id, Scope: rpc.ScopeRemote}, lines: linesOn(w, stop),
		assistants: make(chan []byte, 1)}
	s.log.Info("wsserver: events opened", "device", id)
	defer s.log.Info("wsserver: events closed", "device", id)

	e.mu.Lock()
	attached := s.attach(e)
	defer s.detach(e)
	if attached {
		err = e.write(opened)
	}
	e.mu.Unlock()
	defer e.close()
	if !attached || err != nil {
		return
	}
	go e.sendAssistants(ctx)
	e.keepAlive(ctx)
}
