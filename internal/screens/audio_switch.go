package screens

import (
	"context"
	"errors"
	"sync"
)

// An audio switch runs its transitions off the stream's input loop so
// waiting for Core Audio never delays a video ack, ping or touch.
type audioSwitch struct {
	run func(context.Context) error
	say func(error)

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
	closed bool
}

func (s *audioSwitch) set(ctx context.Context, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || ctx.Err() != nil {
		return
	}
	if s.cancel != nil {
		if on {
			return
		}
		s.cancel()
		s.cancel = nil
	}
	prev := s.done
	done := make(chan struct{})
	s.done = done
	var cancel context.CancelFunc
	if on {
		ctx, cancel = context.WithCancel(ctx)
		s.cancel = cancel
	}
	go func() {
		defer close(done)
		if prev != nil {
			<-prev
		}
		if ctx.Err() != nil {
			return
		}
		if !on {
			s.say(nil)
			return
		}
		err := s.run(ctx)
		s.mu.Lock()
		stopped := ctx.Err() != nil
		if s.done == done {
			s.cancel = nil
		}
		s.mu.Unlock()
		cancel()
		// Host shutdown can cancel the source before the stream context.
		if !stopped && !errors.Is(err, context.Canceled) {
			s.say(err)
		}
	}()
}

func (s *audioSwitch) stop() {
	s.mu.Lock()
	s.closed = true
	if s.cancel != nil {
		s.cancel()
	}
	done := s.done
	s.mu.Unlock()
	if done != nil {
		<-done
	}
}
