package wsserver

import (
	"testing"
	"time"
)

// ShortenTimeouts sets the hello and pairing deadlines and the cap on
// unproven connections for one test.
func ShortenTimeouts(t *testing.T, hello, pair time.Duration, unproven int32) {
	oldHello, oldPair, oldCap := remoteHelloTimeout, pairTimeout, maxUnproven
	remoteHelloTimeout, pairTimeout, maxUnproven = hello, pair, unproven
	t.Cleanup(func() { remoteHelloTimeout, pairTimeout, maxUnproven = oldHello, oldPair, oldCap })
}

// CapOpen sets how many sockets one remote listener holds, for one test.
func CapOpen(t *testing.T, n int) {
	old := maxOpen
	maxOpen = n
	t.Cleanup(func() { maxOpen = old })
}

// ShortEventsPing makes a quiet event stream ping at once, for one test.
func ShortEventsPing(t *testing.T, every time.Duration) {
	old := eventsPing
	eventsPing = every
	t.Cleanup(func() { eventsPing = old })
}

// SlowWatchTakesAssistants sends lists to a stream whose Watch reads nothing:
// none waits, and the newest is kept.
func SlowWatchTakesAssistants(t *testing.T, lists ...[]byte) {
	e := &events{assistants: make(chan []byte, 1)}
	e.mu.Lock() // a line stuck on its way out
	defer e.mu.Unlock()
	for _, list := range lists {
		e.Send("watch", assistantsChanged, list)
	}
	if got := <-e.assistants; string(got) != string(lists[len(lists)-1]) {
		t.Fatalf("kept %s", got)
	}
}
