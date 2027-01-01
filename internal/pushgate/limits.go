package pushgate

import (
	"net/netip"
	"sync"
	"time"
)

// HostBurst bounds how many pushes one host may send per minute: a host
// updates each phone's Live Activity every few seconds while agents work.
// Tokens are unguessable, so the exposure is our APNs quota, not a user.
const HostBurst = 240

// tokenBurst bounds pushes to one token per minute from everyone: the token
// is what an abuser targets, and identities are free to mint.
const tokenBurst = 120

// Play Integrity decodes a minute. Phones sign on connect when a grant is
// missing, changed or over three days old. Hosts are free to mint, so the
// address and the total are what keep a flood from spending Google's quota.
const (
	decodesPerMinute = 20 // by one host, and by one address
	decodesInAll     = 60
)

// Limiter counts events by key in one-minute windows. The zero value is ready.
type Limiter struct {
	mu      sync.Mutex
	windows map[string]window
	pruned  time.Time
}

type window struct {
	since time.Time
	count int
}

func (w window) lapsed(now time.Time) bool { return now.Sub(w.since) > time.Minute }

// Allow admits one more event for key if fewer than limit have come this minute.
func (l *Limiter) Allow(now time.Time, key string, limit int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	// Keys are free to mint, so lapsed ones are dropped once a minute.
	if now.Sub(l.pruned) > time.Minute {
		for k, w := range l.windows {
			if w.lapsed(now) {
				delete(l.windows, k)
			}
		}
		l.pruned = now
	}
	w := l.windows[key]
	if w.lapsed(now) {
		w = window{since: now}
	}
	w.count++
	if l.windows == nil {
		l.windows = map[string]window{}
	}
	l.windows[key] = w
	return w.count <= limit
}

// AddressKey is what an address's limits count by: the address itself, or an
// IPv6 address's /64, which one machine is usually handed whole.
func AddressKey(ip string) string {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is6() || addr.Is4In6() {
		return ip
	}
	prefix, err := addr.Prefix(64)
	if err != nil {
		return ip
	}
	return prefix.String()
}
