// Package pushservice carries a host's pushes to push.repogo.app, each one
// signed HTTPS request, so a host needs no standing connection to send them.
// The service (command push) checks the host's signature here and everything
// else in pushgate, which holds the keys for Apple and Google. Hosts up to
// 0.1.60 push on their link to the relay instead (passthrough).
package pushservice

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/repogoapp/host/internal/device"
)

// Path is where the service takes a push: a POST whose body is a
// pushgate.PushRequest.
const Path = "/v1/push"

// The headers that prove which host a request is from. The signature covers
// the service's name, the time and the body.
const (
	headerKey       = "RepoGo-Host-Key"
	headerTime      = "RepoGo-Time"
	headerSignature = "RepoGo-Signature"
)

// clockSkew is how far a request's time may be from the service's, which
// bounds how long a copied request stays good.
const clockSkew = 5 * time.Minute

// reasonClock refuses a request whose time is off; the reply's Date header says
// what time it is, and the host signs again by that.
const reasonClock = "clock"

// answer is the body of a refusal: Code is a jsonrpc code, as the
// host's senders read it, and Reason is reasonClock or empty.
type answer struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Reason  string `json:"reason,omitempty"`
}

// message is what the host signs: tag first and the name length-framed, so no
// other signature its identity key makes can read as a push.
func message(service string, at int64, body []byte) []byte {
	sum := sha256.Sum256(body)
	msg := []byte("repogo-push-request-v1")
	msg = binary.BigEndian.AppendUint16(msg, uint16(len(service)))
	msg = append(msg, service...)
	msg = binary.BigEndian.AppendUint64(msg, uint64(at))
	return append(msg, sum[:]...)
}

func sign(h http.Header, host *device.Identity, service string, at time.Time, body []byte) {
	ms := at.UnixMilli()
	h.Set(headerKey, base64.RawURLEncoding.EncodeToString(host.Public))
	h.Set(headerTime, strconv.FormatInt(ms, 10))
	h.Set(headerSignature, base64.RawURLEncoding.EncodeToString(host.Sign(message(service, ms, body))))
}

var (
	errSignature = errors.New("the request isn't signed by a host")
	errClock     = errors.New("the request's time is too far from the service's")
)

// verify answers which host signed body for service.
func verify(h http.Header, service string, now time.Time, body []byte) (device.ID, error) {
	pub, err := base64.RawURLEncoding.DecodeString(h.Get(headerKey))
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return "", errSignature
	}
	sig, err := base64.RawURLEncoding.DecodeString(h.Get(headerSignature))
	if err != nil {
		return "", errSignature
	}
	ms, err := strconv.ParseInt(h.Get(headerTime), 10, 64)
	if err != nil || !ed25519.Verify(pub, message(service, ms, body), sig) {
		return "", errSignature
	}
	if now.Sub(time.UnixMilli(ms)).Abs() > clockSkew {
		return "", errClock
	}
	return device.IDFor(pub), nil
}
