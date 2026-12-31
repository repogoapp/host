package chat

import (
	"context"
	"errors"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/ids"
	"github.com/repogoapp/host/internal/store"
)

type queueSender interface {
	Queue(agent.TurnRequest) (agent.TurnStatus, error)
	StartQueued(turnID string, req agent.TurnRequest) error
	SwitchQueued(ctx context.Context, turnID string, req agent.TurnRequest, reserve agent.ReserveSession) (agent.TurnStatus, error)
}

// queue leaves t in the chat's queue for target, the agent it was sent to,
// when the chat can't change agents yet. OpenQueued starts it.
func (s *Service) queue(id store.ChatID, t Turn, target agent.Kind) (agent.TurnStatus, error) {
	sender, ok := s.d.Sender.(queueSender)
	if !ok {
		return agent.TurnStatus{}, errkind.ErrUnavailable
	}
	if err := s.checkIn(id, &t); err != nil {
		return agent.TurnStatus{}, err
	}
	info, err := s.d.Cache.Info(id)
	if err != nil {
		return agent.TurnStatus{}, err
	}
	attachments, err := agent.SaveUploads(t.Attachments)
	if err != nil {
		return agent.TurnStatus{}, err
	}
	status, err := sender.Queue(agent.TurnRequest{ChatID: string(id), Cwd: info.CWD, Agent: target, Prompt: t.Prompt,
		Config: t.Config, Attachments: attachments, Device: t.Device, Parent: string(info.ParentID), Picked: true})
	if err == nil && info.ResolvedAt != nil {
		_ = s.d.Cache.SetResolved(id, false, time.Now())
	}
	return status, err
}

// A turn ends before its last lines are written or read into the cache, which
// looks like a history that changed under the switch: read it again first.
const (
	settleTries = 6
	settleWait  = 500 * time.Millisecond
)

// The queue shows this to the user when the history never settles.
var errUnread = errkind.New(errkind.Unavailable, "couldn't read the whole chat to hand it over, try again")

// OpenQueued starts a queued turn on the agent it was sent to, switching the
// chat to it when another has it by now: the Manager's Hooks.Open.
func (s *Service) OpenQueued(ctx context.Context, turnID string, req agent.TurnRequest) error {
	for try := 1; ; try++ {
		err := s.openQueued(ctx, turnID, req)
		if errors.Is(err, chatswitch.ErrBusy) {
			return agent.NotYet(err)
		}
		changed := errors.Is(err, chatswitch.ErrStale) || errors.Is(err, store.ErrBoundary)
		if !changed {
			return err
		}
		if try == settleTries {
			if s.d.Log != nil {
				s.d.Log.Warn("handoff: queued switch gave up", "err", err)
			}
			return errUnread
		}
		if try > 1 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(settleWait):
			}
		}
		s.d.Sync.Once(ctx)
	}
}

func (s *Service) openQueued(ctx context.Context, turnID string, req agent.TurnRequest) error {
	sender, ok := s.d.Sender.(queueSender)
	if !ok {
		return errkind.ErrUnavailable
	}
	id := store.ChatID(req.ChatID)
	_, active, err := s.d.Cache.WatchSource(id)
	if err != nil {
		return err
	}
	head := chatswitch.Head{Agent: active.Session.Kind(), Position: active.Position}
	if !req.Picked && req.Agent != head.Agent {
		// Its model and level were the other agent's.
		req.Agent, req.Config.Model, req.Config.ReasoningLevel = head.Agent, "", ""
	}
	starts := active.Placeholder()
	var replace store.ChatID
	if req.Agent == head.Agent && !starts {
		if replace, err = s.unwrittenHead(id, active); err != nil {
			return err
		}
		if replace == "" {
			req.SessionID = active.Session.SessionID()
			return sender.StartQueued(turnID, req)
		}
	}
	t := Turn{Prompt: req.Prompt, Config: req.Config, Device: req.Device}
	_, err = s.openSession(ctx, id, head, req.Agent, ids.New(), t,
		opening{replace: replace, fork: starts, queued: &req, turnID: turnID})
	return err
}
