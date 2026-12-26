package hostsetup

import (
	"context"
	"reflect"
	"sync"
)

// Keeper answers with the setup as last read and checks it again behind the
// answer: a read asks every CLI, and some of those ask the network.
type Keeper struct {
	Sources
	ctx     context.Context
	changed func(Setup)

	mu   sync.Mutex
	last *Setup
	// begun counts reads as they start; kept is the one last came from, so a
	// slow read never replaces a later one's answer.
	begun, kept int
	// reading is closed when the check now running ends; nil when none is.
	reading chan struct{}
}

// NewKeeper reads src until ctx ends, and tells changed each setup that
// differs from the one before.
func NewKeeper(ctx context.Context, src Sources, changed func(Setup)) *Keeper {
	return &Keeper{Sources: src, ctx: ctx, changed: changed}
}

// Get is the setup as last read, or the first read's when there is none yet.
// refresh reads everything again first.
func (k *Keeper) Get(ctx context.Context, refresh bool) Setup {
	if refresh {
		out, _ := k.read(ctx, true)
		return out
	}
	k.mu.Lock()
	if k.reading == nil {
		k.reading = make(chan struct{})
		go k.check(k.reading)
	}
	last, reading := k.last, k.reading
	k.mu.Unlock()
	if last == nil {
		select {
		case <-reading:
		case <-ctx.Done():
		}
		k.mu.Lock()
		last = k.last
		k.mu.Unlock()
	}
	if last == nil {
		return Snapshot(ctx, k.Sources, false)
	}
	out := *last
	k.settings(&out)
	return out
}

// Changed reads everything again and tells every device, after a sign-in or
// an install.
func (k *Keeper) Changed() {
	out, _ := k.read(k.ctx, true)
	k.changed(out)
}

func (k *Keeper) check(done chan struct{}) {
	out, moved := k.read(k.ctx, false)
	k.mu.Lock()
	k.reading = nil
	k.mu.Unlock()
	close(done)
	if moved {
		k.changed(out)
	}
}

// read keeps what it reads, and reports whether that replaced a different setup.
func (k *Keeper) read(ctx context.Context, refresh bool) (out Setup, moved bool) {
	k.mu.Lock()
	k.begun++
	n := k.begun
	k.mu.Unlock()
	out = Snapshot(ctx, k.Sources, refresh)
	k.mu.Lock()
	defer k.mu.Unlock()
	// A read cut short says every CLI is signed out.
	if n < k.kept || ctx.Err() != nil {
		return out, false
	}
	if k.last != nil {
		// Settings push their own change.
		was := *k.last
		was.GitHub, was.Options = out.GitHub, out.Options
		moved = !reflect.DeepEqual(was, out)
	}
	k.last, k.kept = &out, n
	return out, moved
}
