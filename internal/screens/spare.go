package screens

import (
	"context"
	"sync"
	"time"
)

// spareFor is how long a spare waits for its stream: a phone's follows its
// ask for the view by about half a second.
const spareFor = 5 * time.Second

// spareCapture is a Mac screen's capture started when a phone asks for the
// view, ahead of its stream. Screen Sharing starts and makes its half of the
// sign-in meanwhile, which needs no password; the stream brings that.
type spareCapture struct {
	mu    sync.Mutex
	child *child
	// end lets the child be killed if it won't exit once its input closes.
	end context.CancelFunc
}

// start starts args as the spare, unless one waits already. It outlives ctx,
// the ask it's for; one no stream takes within wait is closed.
func (s *spareCapture) start(ctx context.Context, args []string, wait time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.child != nil {
		return
	}
	ctx, end := context.WithCancel(context.WithoutCancel(ctx))
	k, err := startChild(ctx, args)
	if err != nil {
		end()
		return // the stream starts its own, and says why it can't
	}
	s.child, s.end = k, end
	time.AfterFunc(wait, func() {
		s.mu.Lock()
		unused := s.child == k
		if unused {
			s.child = nil
		}
		s.mu.Unlock()
		if unused {
			end()
			k.stdin.Close()
			_ = k.finish()
		}
	})
}

// take hands the spare to a stream that ends with ctx, or nil when none waits.
func (s *spareCapture) take(ctx context.Context) *child {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := s.child
	if k != nil {
		s.child = nil
		context.AfterFunc(ctx, s.end)
	}
	return k
}
