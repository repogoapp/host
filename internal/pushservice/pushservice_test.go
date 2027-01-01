package pushservice

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/pushgate"
)

// service is a push service on loopback that hands what its gate passes to
// deliver. wrap, when set, sits in front of it, as Fly's proxy does.
func service(t *testing.T, deliver pushgate.Deliver, wrap func(http.Handler) http.Handler) string {
	t.Helper()
	var h http.Handler = &Server{
		Name: "127.0.0.1", Address: func(r *http.Request) string { return r.RemoteAddr }, Log: slog.New(slog.DiscardHandler),
		Gate: pushgate.New(deliver, func([]byte, []byte, []byte, []byte, string, time.Time) error { return nil }),
	}
	if wrap != nil {
		h = wrap(h)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}

func identity(t *testing.T) *device.Identity {
	t.Helper()
	id, err := device.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func client(t *testing.T, url string, host *device.Identity) *Client {
	t.Helper()
	c, err := NewClient(url, host)
	if err != nil {
		t.Fatal(err)
	}
	c.waits = []time.Duration{time.Millisecond, time.Millisecond}
	return c
}

// granted is a push to a phone that granted host its token.
func granted(t *testing.T, host device.ID) pushgate.PushRequest {
	t.Helper()
	phone := identity(t)
	target := phone.GrantPush(host, device.PushTarget{Service: device.PushAPNs, Token: "abcd", Environment: pushgate.EnvironmentSandbox, GrantedAt: time.Now().UnixMilli()})
	return pushgate.PushRequest{
		Token: target.Token, Environment: target.Environment, Payload: []byte(`{"sealed":"x"}`),
		Grant: pushgate.PushGrant{Device: phone.ID, PublicKey: phone.Public, GrantedAt: target.GrantedAt, Signature: target.Grant},
	}
}

func wantCode(t *testing.T, err error, code int) {
	t.Helper()
	var rpcErr *jsonrpc.Error
	if !errors.As(err, &rpcErr) || rpcErr.Code != code {
		t.Fatalf("err = %v, want code %d", err, code)
	}
}

func TestAPushIsDeliveredForTheHostThatSignedIt(t *testing.T) {
	var got []pushgate.PushRequest
	url := service(t, func(_ context.Context, req pushgate.PushRequest) error {
		got = append(got, req)
		return nil
	}, nil)
	host := identity(t)
	req := granted(t, host.ID)
	if err := client(t, url, host).Push(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Token != "abcd" || string(got[0].Payload) != string(req.Payload) {
		t.Fatalf("delivered %+v", got)
	}
	// Another host holding the same grant may not use it.
	wantCode(t, client(t, url, identity(t)).Push(t.Context(), req), jsonrpc.CodeDenied)
	if len(got) != 1 {
		t.Fatal("a push went out on another host's grant")
	}
}

func TestADeadTokenIsNotFound(t *testing.T) {
	url := service(t, func(context.Context, pushgate.PushRequest) error {
		return pushgate.ErrUnregistered
	}, nil)
	host := identity(t)
	wantCode(t, client(t, url, host).Push(t.Context(), granted(t, host.ID)), jsonrpc.CodeNotFound)
}

func TestTheSignatureCoversTheServiceTheTimeAndTheBody(t *testing.T) {
	host, now, body := identity(t), time.Now(), []byte(`{"token":"abcd"}`)
	h := http.Header{}
	sign(h, host, "push.test", now, body)
	if id, err := verify(h, "push.test", now, body); err != nil || id != host.ID {
		t.Fatalf("verify = %q, %v", id, err)
	}
	if _, err := verify(h, "other.test", now, body); !errors.Is(err, errSignature) {
		t.Errorf("another service: %v", err)
	}
	if _, err := verify(h, "push.test", now, []byte(`{"token":"ef"}`)); !errors.Is(err, errSignature) {
		t.Errorf("another body: %v", err)
	}
	if _, err := verify(h, "push.test", now.Add(clockSkew+time.Second), body); !errors.Is(err, errClock) {
		t.Errorf("an old request: %v", err)
	}
	moved := h.Clone()
	moved.Set(headerTime, "1")
	if _, err := verify(moved, "push.test", now, body); !errors.Is(err, errSignature) {
		t.Errorf("a changed time: %v", err)
	}
	if _, err := verify(http.Header{}, "push.test", now, body); !errors.Is(err, errSignature) {
		t.Errorf("no signature: %v", err)
	}
}

// A machine whose clock is wrong still gets its pushes out: the service's
// refusal says the time, and the host signs by that from then on.
func TestAWrongClockIsLearned(t *testing.T) {
	requests := 0
	url := service(t, func(context.Context, pushgate.PushRequest) error { return nil }, func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests++
			next.ServeHTTP(w, r)
		})
	})
	host := identity(t)
	c := client(t, url, host)
	c.ahead.Store(int64(-time.Hour))
	for range 2 {
		if err := c.Push(t.Context(), granted(t, host.ID)); err != nil {
			t.Fatal(err)
		}
	}
	if requests != 3 {
		t.Fatalf("%d requests, want the second push to need one", requests)
	}
}

// A push the service never got is sent again; one it refused or may have
// delivered is not.
func TestOnlyAPushThatNeverArrivedIsSentAgain(t *testing.T) {
	for name, tc := range map[string]struct {
		status, want int
	}{
		"a deploy":            {http.StatusServiceUnavailable, 3},
		"a broken service":    {http.StatusInternalServerError, 1},
		"a page in its place": {http.StatusOK, 1},
	} {
		tries := 0
		url := service(t, nil, func(http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				tries++
				w.WriteHeader(tc.status)
			})
		})
		host := identity(t)
		if err := client(t, url, host).Push(t.Context(), granted(t, host.ID)); err == nil || tries != tc.want {
			t.Errorf("%s: %d tries (%v), want %d", name, tries, err, tc.want)
		}
	}
	host := identity(t)
	if err := client(t, "http://127.0.0.1:1", host).Push(t.Context(), granted(t, host.ID)); !errors.Is(err, errNotSent) {
		t.Errorf("nothing listening: %v", err)
	}
}

func TestAHostIsHeldToItsPushesAMinute(t *testing.T) {
	url := service(t, func(context.Context, pushgate.PushRequest) error { return nil }, nil)
	host := identity(t)
	c, req := client(t, url, host), granted(t, host.ID)
	// Refused by the gate, which still counts: a flood of bad pushes is a flood.
	req.Token = ""
	for range pushgate.HostBurst {
		wantCode(t, c.Push(t.Context(), req), jsonrpc.CodeInvalidParams)
	}
	wantCode(t, c.Push(t.Context(), granted(t, host.ID)), jsonrpc.CodeDenied)
	other := identity(t)
	if err := client(t, url, other).Push(t.Context(), granted(t, other.ID)); err != nil {
		t.Fatalf("another host: %v", err)
	}
}

func TestABodyOverTheLimitIsRefused(t *testing.T) {
	url := service(t, nil, nil)
	res, err := http.Post(url, "application/json", strings.NewReader(strings.Repeat("x", maxBody+1)))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %s", res.Status)
	}
}
