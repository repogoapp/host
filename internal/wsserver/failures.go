package wsserver

import (
	"sync"
	"time"
)

// failures counts each device id's failed passthrough hellos in a window, so
// a run of them is logged once. It refuses nothing: a per-id block would let
// anyone who knows a phone's id lock it out, a global one every phone, and
// through the relay every phone shares one address. A failed hello costs one
// signature check, inside maxUnproven.
type failures struct {
	mu     sync.Mutex
	window time.Time
	counts map[string]int
	now    func() time.Time
}

const (
	failureWindow = time.Minute
	// maxFailureIDs bounds the map; past it the window starts over.
	maxFailureIDs = 1024
)

// failed records a failed hello; true when it is the first in the window,
// the one worth logging.
func (f *failures) failed(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.roll()
	f.counts[id]++
	return f.counts[id] == 1
}

// roll starts a new window when this one is over or full.
func (f *failures) roll() {
	now := f.now()
	if f.counts == nil || now.Sub(f.window) > failureWindow || len(f.counts) >= maxFailureIDs {
		f.counts = map[string]int{}
		f.window = now
	}
}
