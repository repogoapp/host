package apps

import (
	"context"
	"sync"
	"time"
)

const (
	// frontLingers is how long a simulator is still followed after its view closes.
	frontLingers = 10 * time.Second
	// frontRetries is the wait before following a screen again whose follower ended.
	frontRetries = 5 * time.Second
)

// followers is the screens whose app in front is followed: the running
// emulators, and the simulators someone has open. Each costs a process.
type followers struct {
	s  *Service
	mu sync.Mutex
	on map[string]*follower
	// going is the followers still to end; Watch waits for them, so none leaves its process behind.
	going sync.WaitGroup
}

type follower struct {
	cancel context.CancelFunc
	wanted time.Time
}

func (f *followers) look(ctx context.Context) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range append(f.s.d.Screens.Viewed(), f.s.d.RunningEmulators()...) {
		if one := f.on[id]; one != nil {
			one.wanted = time.Now()
			continue
		}
		following, cancel := context.WithCancel(ctx)
		one := &follower{cancel, time.Now()}
		f.on[id] = one
		f.going.Go(func() { f.follow(following, id, one) })
	}
	for _, one := range f.on {
		if time.Since(one.wanted) > frontLingers {
			one.cancel()
		}
	}
}

func (f *followers) follow(ctx context.Context, id string, one *follower) {
	defer one.cancel()
	if err := f.s.d.Screens.Front(ctx, id, func(app string) { f.s.setFront(id, app) }); err != nil && ctx.Err() == nil {
		f.s.d.Log.Debug("apps: app in front not followed", "screen", id, "err", err)
	}
	f.s.setFront(id, "")
	select {
	case <-ctx.Done():
	case <-time.After(frontRetries):
	}
	f.mu.Lock()
	delete(f.on, id)
	f.mu.Unlock()
}

func (f *followers) stop() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, one := range f.on {
		one.cancel()
	}
}

func (s *Service) setFront(screenID, appID string) {
	s.mu.Lock()
	if appID == "" {
		delete(s.front, screenID)
	} else {
		s.front[screenID] = appID
	}
	s.mu.Unlock()
	s.askEmulators() // opening or leaving an app is when what runs there changes
}
