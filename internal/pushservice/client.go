package pushservice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/pushgate"
)

// idleTimeout keeps a connection for the next push in a burst, such as a Live
// Activity's updates, and for no longer: a quiet host holds none open.
const idleTimeout = 5 * time.Second

// sendTimeout bounds one try, the service's own call to Apple or Google included.
const sendTimeout = 15 * time.Second

// Client sends a host's pushes to the service at URL.
type Client struct {
	url, service string
	host         *device.Identity
	http         *http.Client
	// waits are the pauses before trying again a push that never arrived, as
	// while the service restarts.
	waits []time.Duration
	// ahead is how far the service's clock is ahead of this machine's, learned
	// when it refuses a request's time.
	ahead atomic.Int64
}

// NewClient sends as host to the service at base, as https://push.repogo.app.
func NewClient(base string, host *device.Identity) (*Client, error) {
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" {
		return nil, fmt.Errorf("push service %q isn't a URL", base)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.IdleConnTimeout = idleTimeout
	return &Client{
		url: u.JoinPath(Path).String(), service: u.Hostname(), host: host,
		// A redirect would carry the signed request somewhere else.
		http: &http.Client{Transport: transport, Timeout: sendTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		waits: []time.Duration{time.Second, 4 * time.Second},
	}, nil
}

// errNotSent is a push that never reached the service, so sending it again
// can't show it twice.
var errNotSent = errors.New("the push service can't be reached")

// Push has the service deliver req through APNs or FCM. A refusal is a
// *jsonrpc.Error with the service's code; CodeNotFound is a dead token.
func (c *Client) Push(ctx context.Context, req pushgate.PushRequest) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	err = c.send(ctx, body)
	for _, wait := range c.waits {
		if !errors.Is(err, errNotSent) {
			return err
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return err
		}
		err = c.send(ctx, body)
	}
	return err
}

// send is one try, signed again once if this machine's clock is off.
func (c *Client) send(ctx context.Context, body []byte) error {
	err := c.post(ctx, body)
	if errors.Is(err, errClock) {
		err = c.post(ctx, body)
	}
	return err
}

// post sends body once.
func (c *Client) post(ctx context.Context, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	sign(req.Header, c.host, c.service, time.Now().Add(time.Duration(c.ahead.Load())), body)
	res, err := c.http.Do(req)
	if err != nil {
		var dial *net.OpError
		if errors.As(err, &dial) && dial.Op == "dial" {
			return fmt.Errorf("%w: %w", errNotSent, err)
		}
		return err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNoContent {
		return nil
	}
	return c.refusal(res)
}

// refusal is what res says went wrong. One over the time also teaches ahead.
func (c *Client) refusal(res *http.Response) error {
	var refused answer
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<10)).Decode(&refused); err != nil || refused.Code == 0 {
		// Not the service's own answer: the proxy in front has no service to
		// hand the request to, as during a deploy.
		if res.StatusCode == http.StatusBadGateway || res.StatusCode == http.StatusServiceUnavailable {
			return fmt.Errorf("%w: %s", errNotSent, res.Status)
		}
		return fmt.Errorf("push service: %s", res.Status)
	}
	if refused.Reason == reasonClock {
		if at, err := http.ParseTime(res.Header.Get("Date")); err == nil {
			c.ahead.Store(int64(time.Until(at)))
		}
		return errClock
	}
	return &jsonrpc.Error{Code: refused.Code, Message: refused.Message}
}
