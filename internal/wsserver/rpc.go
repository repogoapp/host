package wsserver

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/rpc"
)

// The headers of a call over plain HTTPS: the device, when it signed, and its
// signature over device.CallMessage. The key comes only with a pairing, from a
// device this host doesn't hold yet. Both are standard base64.
const (
	CallDeviceHeader    = "RepoGo-Device"
	CallKeyHeader       = "RepoGo-Key"
	CallTimeHeader      = "RepoGo-Time"
	CallSignatureHeader = "RepoGo-Signature"
)

const (
	// maxCallBody bounds a call read before its signature is checked.
	maxCallBody = 1 << 20
	// callWindow is how far a call's time may be from this machine's.
	callWindow = 5 * time.Minute
)

// handleRemoteCall is POST /rpc over passthrough TLS: one JSON-RPC request and
// its reply, for the Apple Watch, whose system blocks sockets. URLSession
// gives no TLS exporter to sign, so each call signs the host, the time and
// its own body instead, and is taken once.
func (s *Server) handleRemoteCall(w http.ResponseWriter, r *http.Request, unproven *atomic.Int32) {
	if id, msg := s.readCall(w, r, unproven); msg != nil {
		s.answer(w, s.cfg.Router.Dispatch(r.Context(), rpc.Caller{Device: id, Scope: rpc.ScopeRemote}, msg))
	}
}

// readCall reads and authenticates one signed request. A nil message means it
// was refused, and answered.
func (s *Server) readCall(w http.ResponseWriter, r *http.Request, unproven *atomic.Int32) (device.ID, *jsonrpc.Message) {
	if r.TLS == nil {
		http.Error(w, "TLS required", http.StatusForbidden)
		return "", nil
	}
	defer unproven.Add(-1)
	if unproven.Add(1) > maxUnproven {
		http.Error(w, "too many connections waiting", http.StatusServiceUnavailable)
		return "", nil
	}

	control := http.NewResponseController(w)
	control.SetReadDeadline(time.Now().Add(remoteHelloTimeout))
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCallBody))
	control.SetReadDeadline(time.Time{})
	if err != nil {
		http.Error(w, "bad body", http.StatusBadRequest)
		return "", nil
	}
	msg, err := jsonrpc.Decode(body)
	if err != nil || !msg.IsRequest() {
		http.Error(w, "not a JSON-RPC request", http.StatusBadRequest)
		return "", nil
	}
	id := device.ID(r.Header.Get(CallDeviceHeader))
	if refused := s.checkCall(r.Header, id, body, msg); refused != nil {
		if s.failures.failed(string(id)) {
			s.log.Warn("wsserver: call refused", "device", id, "err", refused.Message)
		}
		s.answer(w, jsonrpc.Fail(msg.ID, refused.Code, refused.Message))
		return "", nil
	}
	return id, msg
}

// checkCall authenticates one call: a paired device's signature, or while a
// pairing code is live a stranger's, for an Unpaired method only.
func (s *Server) checkCall(h http.Header, id device.ID, body []byte, msg *jsonrpc.Message) *jsonrpc.Error {
	sig, _ := base64.StdEncoding.DecodeString(h.Get(CallSignatureHeader))
	sentMS, err := strconv.ParseInt(h.Get(CallTimeHeader), 10, 64)
	if err != nil {
		return errNotPaired
	}
	signed, err := device.CallMessage(s.cfg.Devices.Identity().ID, id, sentMS, body)
	if err != nil {
		return errNotPaired
	}
	if s.cfg.Devices.Verify(id, signed, sig) != nil {
		key, _ := base64.StdEncoding.DecodeString(h.Get(CallKeyHeader))
		if !s.cfg.Router.Unpaired(msg.Method) || !s.strangerSigned(id, key, signed, sig) {
			return errNotPaired
		}
		if !pairsItself(msg, id) {
			return errPairsAnother
		}
	}
	if off := time.Since(time.UnixMilli(sentMS)); off > callWindow || off < -callWindow {
		return &jsonrpc.Error{Code: jsonrpc.CodeUnavailable, Message: "This device's clock and the environment's are more than 5 minutes apart."}
	}
	if !s.calls.first(sha256.Sum256(signed), time.Now()) {
		return &jsonrpc.Error{Code: jsonrpc.CodeDenied, Message: "this call was already made"}
	}
	return nil
}

func (s *Server) answer(w http.ResponseWriter, reply *jsonrpc.Message) {
	b, err := s.cfg.Router.Encode(reply)
	if err != nil {
		http.Error(w, "no reply", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Write(b)
}

var errPairsAnother = &jsonrpc.Error{Code: jsonrpc.CodeDenied, Message: "a device may only pair its own key"}

// pairsItself reports whether an unpaired call names the key that signed it.
func pairsItself(msg *jsonrpc.Message, id device.ID) bool {
	var joiner struct {
		DeviceID device.ID `json:"device_id"`
	}
	return json.Unmarshal(msg.Params, &joiner) == nil && joiner.DeviceID == id
}

// madeCalls remembers each call while its time is still accepted, so one
// can't be sent again. Only signed calls get in, so strangers can't fill it.
type madeCalls struct {
	mu    sync.Mutex
	seen  map[[sha256.Size]byte]time.Time
	swept time.Time
}

func (c *madeCalls) first(call [sha256.Size]byte, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = map[[sha256.Size]byte]time.Time{}
	}
	if now.Sub(c.swept) > time.Minute {
		c.swept = now
		for k, at := range c.seen {
			// Twice the window: a call may be signed that far ahead.
			if now.Sub(at) > 2*callWindow {
				delete(c.seen, k)
			}
		}
	}
	if _, made := c.seen[call]; made {
		return false
	}
	c.seen[call] = now
	return true
}
