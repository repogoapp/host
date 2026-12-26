package assistants

import (
	"context"
	"sync"
)

// usagePauser is a driver whose app holds a session's voice at a usage limit
// until the user goes on: usagePaused reads the hold and what the app says
// of it, continueUsage goes on.
type usagePauser interface {
	usagePaused(context.Context) (message string, paused bool)
	continueUsage(context.Context) error
}

// UsagePause is a session held at a usage limit, for its device to answer.
type UsagePause struct {
	// Device started the session; it alone is asked.
	Device string
	// Assistant is its name, and Message what it says of the limit.
	Assistant, Message string
}

// usagePauses is the question each held session has out. One hold is asked
// about once: a no, or an answer that never came, isn't asked again until
// the hold clears.
type usagePauses struct {
	mu sync.Mutex
	// ctx is Run's, which the questions live under; nil until it runs.
	ctx context.Context
	// ask asks the device whether to go on, and waits; nil asks nothing.
	ask func(context.Context, UsagePause) bool
	// asking withdraws each question that is out, by assistant.
	asking map[string]context.CancelFunc
	// answered is each hold already asked about.
	answered map[string]bool
}

// OnUsagePause sets what asks a session's device whether to go on past a
// usage limit. It waits for the answer, and ends early when its context
// does: the hold cleared on the Mac, or the session ended.
func (s *Service) OnUsagePause(ask func(context.Context, UsagePause) bool) {
	s.usage.mu.Lock()
	s.usage.ask = ask
	s.usage.mu.Unlock()
}

// usagePaused reads each owned session's hold, asks its device about a new
// one and withdraws the question of one that cleared. It answers which
// assistants are held: their sessions aren't over, whatever their state.
func (s *Service) usagePaused(ctx context.Context) map[string]bool {
	var held map[string]bool
	for _, d := range s.drivers {
		p, ok := d.(usagePauser)
		if !ok {
			continue
		}
		id, device := d.id(), s.ownerOf(d.id())
		message, paused := "", false
		if device != "" {
			message, paused = p.usagePaused(ctx)
		}
		if paused {
			if held == nil {
				held = map[string]bool{}
			}
			held[id] = true
		}
		s.usage.mu.Lock()
		u := &s.usage
		switch stop := u.asking[id]; {
		case !paused:
			if stop != nil {
				stop()
				delete(u.asking, id)
			}
			delete(u.answered, id)
		case stop == nil && !u.answered[id] && u.ask != nil && u.ctx != nil:
			asking, stop := context.WithCancel(u.ctx)
			if u.asking == nil {
				u.asking, u.answered = map[string]context.CancelFunc{}, map[string]bool{}
			}
			u.asking[id] = stop
			go s.askUsage(asking, p, id, UsagePause{Device: device, Assistant: d.name(), Message: message})
		}
		s.usage.mu.Unlock()
	}
	return held
}

// askUsage asks the device and goes on at its yes. The hold counts as
// answered either way, so the moment before the press takes isn't a new one.
func (s *Service) askUsage(ctx context.Context, p usagePauser, id string, pause UsagePause) {
	yes := s.usage.ask(ctx, pause)
	// Withdrawn: the hold cleared, and the watch has already forgotten it.
	if ctx.Err() != nil {
		return
	}
	var err error
	if yes {
		err = p.continueUsage(ctx)
	}
	s.usage.mu.Lock()
	if stop := s.usage.asking[id]; stop != nil {
		stop()
		delete(s.usage.asking, id)
	}
	s.usage.answered[id] = true
	s.usage.mu.Unlock()
	s.log.Debug("assistants: usage pause answered", "assistant", id, "device", pause.Device, "continue", yes, "err", err)
}

// ownerOf is the device that started the assistant's session, "" for none.
func (s *Service) ownerOf(id string) string {
	s.owned.mu.Lock()
	defer s.owned.mu.Unlock()
	return s.owned.by[id].device
}
