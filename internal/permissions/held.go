package permissions

import (
	"context"
	"runtime"
	"strings"
	"sync"
	"time"
)

// Held is whether this host may control every app in bundleIDs (any with
// none), as a fresh process answers (ExecProbe): macOS's Accessibility check
// can crash the process making it (12-19 at boot; always under launchd on
// 27.2). A yes is kept for the host's life; a no or a failed probe is asked
// again after heldRetry, doubling up to heldRetryMax.
func Held(bundleIDs []string) bool {
	if runtime.GOOS != "darwin" {
		return MayControl(bundleIDs, false)
	}
	return held.get(bundleIDs)
}

// heldNow is Held as a Granted, for the Service.
func heldNow(targets []string) Granted {
	return Granted{IDAppControl: Held(targets)}
}

// heldFirst is the first answer the host got, as a Granted: what it started
// with, so Service.Watch still restarts it for a grant made since, even once
// Held has seen the grant.
func heldFirst(targets []string) Granted {
	if runtime.GOOS != "darwin" {
		return heldNow(targets)
	}
	return Granted{IDAppControl: held.first(targets)}
}

// heldRetry is how long Held first waits before asking again after a no, and
// heldRetryMax the longest, as the wait doubles.
var (
	heldRetry    = 5 * time.Second
	heldRetryMax = 5 * time.Minute
)

var held = &heldCache{probe: ExecProbe}

// heldCache is each set of apps' yes, the first answer each got, and when a
// no may be asked again and how long the wait after it is.
type heldCache struct {
	probe func(context.Context, []string) (Granted, error)
	now   func() time.Time

	mu      sync.Mutex
	yes     map[string]bool
	firsts  map[string]bool
	retryAt map[string]time.Time
	wait    map[string]time.Duration
}

func (c *heldCache) get(ids []string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ask(strings.Join(ids, ","), ids)
}

// first is the first answer for ids, asking for it if there's none yet.
func (c *heldCache) first(ids []string) bool {
	key := strings.Join(ids, ",")
	c.mu.Lock()
	defer c.mu.Unlock()
	if ok, found := c.firsts[key]; found {
		return ok
	}
	return c.ask(key, ids)
}

func (c *heldCache) ask(key string, ids []string) bool {
	if c.yes[key] {
		return true
	}
	now := time.Now
	if c.now != nil {
		now = c.now
	}
	if now().Before(c.retryAt[key]) {
		return false
	}
	g, err := c.probe(context.Background(), ids)
	ok := err == nil && g[IDAppControl]
	if err == nil {
		if c.firsts == nil {
			c.firsts = map[string]bool{}
		}
		if _, found := c.firsts[key]; !found {
			c.firsts[key] = ok
		}
	}
	if ok {
		if c.yes == nil {
			c.yes = map[string]bool{}
		}
		c.yes[key] = true
		return true
	}
	if c.retryAt == nil {
		c.retryAt, c.wait = map[string]time.Time{}, map[string]time.Duration{}
	}
	wait := c.wait[key]
	if wait == 0 {
		wait = heldRetry
	}
	c.retryAt[key] = now().Add(wait)
	c.wait[key] = min(wait*2, heldRetryMax)
	return false
}
