package pushservice

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/pushgate"
)

// maxBody bounds a request: the phone's proof (device.MaxPushProofBytes, in
// base64), a Play Integrity token and APNs' 4 KB payload.
const maxBody = 96 << 10

// deliverTimeout bounds one push, Apple's or Google's answer included.
const deliverTimeout = 10 * time.Second

// Server answers Path for every host.
type Server struct {
	// Name is the host name requests are signed for, as push.repogo.app.
	Name string
	Gate *pushgate.Gate
	// Address is the caller's address, which the hosts it mints share a
	// budget by; a proxy's header when one is in front.
	Address func(*http.Request) string
	Log     *slog.Logger

	hosts pushgate.Limiter
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		refuse(w, http.StatusRequestEntityTooLarge, answer{Code: jsonrpc.CodeInvalidParams, Message: "the request is too large or was cut short"})
		return
	}
	host, err := verify(r.Header, s.Name, time.Now(), body)
	switch {
	case errors.Is(err, errClock):
		refuse(w, http.StatusUnauthorized, answer{Code: jsonrpc.CodeDenied, Message: err.Error(), Reason: reasonClock})
		return
	case err != nil:
		refuse(w, http.StatusUnauthorized, answer{Code: jsonrpc.CodeDenied, Message: err.Error()})
		return
	}
	if !s.hosts.Allow(time.Now(), string(host), pushgate.HostBurst) {
		refuse(w, http.StatusTooManyRequests, answer{Code: jsonrpc.CodeDenied, Message: "push rate limit"})
		return
	}
	var req pushgate.PushRequest
	if err := json.Unmarshal(body, &req); err != nil {
		refuse(w, http.StatusBadRequest, answer{Code: jsonrpc.CodeInvalidParams, Message: "the body isn't a push"})
		return
	}
	// Apple may have taken it already when a host hangs up, so its leaving
	// doesn't cancel the delivery.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), deliverTimeout)
	defer cancel()
	if err := s.Gate.Send(ctx, host, pushgate.AddressKey(s.Address(r)), req); err != nil {
		refused := pushgate.Refusal(err)
		if refused.Code == jsonrpc.CodeInternal {
			s.Log.Warn("push failed", "host", host, "err", err)
		}
		refuse(w, status(refused.Code), answer{Code: refused.Code, Message: refused.Message})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// status is the HTTP status for a jsonrpc code; the host reads the code.
func status(code int) int {
	switch code {
	case jsonrpc.CodeNotFound:
		return http.StatusNotFound
	case jsonrpc.CodeDenied:
		return http.StatusForbidden
	case jsonrpc.CodeInvalidParams:
		return http.StatusBadRequest
	case jsonrpc.CodeUnavailable:
		return http.StatusServiceUnavailable
	}
	return http.StatusBadGateway
}

func refuse(w http.ResponseWriter, status int, a answer) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(a)
}
