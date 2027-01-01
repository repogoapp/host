package chat

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/idempotency"
	"github.com/repogoapp/host/internal/ids"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
)

// Ordinary sends can overlap. A switch needs the entire interval from a
// provider lookup to enqueue, including time spent saving uploads.
type providerUse struct {
	mu        sync.Mutex
	writers   map[store.ChatID]int
	switching map[store.ChatID]chan struct{}
}

func (u *providerUse) enter(id store.ChatID) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.switching[id] != nil {
		return chatswitch.ErrBusy
	}
	if u.writers == nil {
		u.writers = make(map[store.ChatID]int)
	}
	u.writers[id]++
	return nil
}

func (u *providerUse) leave(id store.ChatID) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.writers[id]--
	if u.writers[id] == 0 {
		delete(u.writers, id)
	}
}

// Deletion cannot overlap a send or wait behind a switch to another session.
func (u *providerUse) tryBegin(id store.ChatID) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.writers[id] > 0 || u.switching[id] != nil {
		return chatswitch.ErrBusy
	}
	u.claim(id)
	return nil
}

func (u *providerUse) claim(id store.ChatID) {
	if u.switching == nil {
		u.switching = make(map[store.ChatID]chan struct{})
	}
	u.switching[id] = make(chan struct{})
}

// Concurrent retries wait for the receipt, then read it before deciding
// whether the expected head is stale.
func (u *providerUse) begin(ctx context.Context, id store.ChatID) error {
	for {
		u.mu.Lock()
		wait := u.switching[id]
		if u.writers[id] > 0 {
			u.mu.Unlock()
			return chatswitch.ErrBusy
		}
		if wait == nil {
			u.claim(id)
			u.mu.Unlock()
			return nil
		}
		u.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (u *providerUse) end(id store.ChatID) {
	u.mu.Lock()
	defer u.mu.Unlock()
	close(u.switching[id])
	delete(u.switching, id)
}

func (u *providerUse) changing(id store.ChatID) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.switching[id] != nil
}

type switchSender interface {
	SendSwitch(context.Context, agent.TurnRequest, agent.ReserveSession) (agent.TurnStatus, error)
	Delegating(kind agent.Kind, sessionID string) bool
}

// maySwitch is who may pick a chat's agent: the user on a device, or an agent
// here in another chat. An outside app keeps to the agent the chat is on.
func (t Turn) maySwitch() bool {
	if t.From != nil {
		return t.From.ChatID != "" && t.From.App == ""
	}
	return t.Device != ""
}

// SendPicked compares the pick with the active session, never with the
// original alias. A caller without a pick follows the current session.
func (s *Service) SendPicked(ctx context.Context, id store.ChatID, t Turn, steer bool, target agent.Kind, position *int, key string) (agent.TurnStatus, bool, error) {
	if !t.maySwitch() {
		return agent.TurnStatus{}, false, errkind.ErrDenied
	}
	steer = steer && t.From == nil // as Steer: an agent's is sent
	id, err := s.ChatAlias(id)
	if err != nil {
		return agent.TurnStatus{}, false, err
	}
	assigned, active, err := s.d.Cache.WatchSource(id)
	if err != nil {
		return agent.TurnStatus{}, false, err
	}
	head := chatswitch.Head{Agent: active.Session.Kind(), Position: active.Position}
	// A crash after reserving a switch can precede the ordinary send reply.
	// Check the durable receipt before treating a retry as a continuation.
	if target == "" {
		target = head.Agent
	}
	if assigned != "" && key != "" {
		k, err := switchKey(assigned, target, key, t)
		if err != nil {
			return agent.TurnStatus{}, false, err
		}
		saved, found, err := s.d.Cache.SwitchReceipt(k)
		if err != nil {
			return agent.TurnStatus{}, false, err
		}
		if found {
			if s.d.Log != nil {
				s.d.Log.Debug("handoff: replay", "position", saved.Position, "delivery", string(saved.Delivery))
			}
			return switchStatus(saved, target)
		}
	}
	if position != nil && *position != head.Position {
		return agent.TurnStatus{}, false, chatswitch.ErrStale
	}
	// A fork no agent has started yet: any agent it's sent to starts it.
	starts := active.Placeholder()
	steer = steer && !starts
	picked := target
	var replace store.ChatID
	if target == head.Agent && !starts {
		if !s.running(id) {
			if replace, err = s.unwrittenHead(id, active); err != nil {
				return agent.TurnStatus{}, false, err
			}
		}
		if replace == "" {
			status, steered, err := s.send(id, t, steer, &head)
			if t.From == nil && errors.Is(err, chatswitch.ErrBusy) {
				status, err = s.queue(id, t, picked)
			}
			return status, steered, err
		}
	} else if steer {
		return agent.TurnStatus{}, false, errkind.ErrInvalid
	}
	if key == "" {
		key = ids.New()
	}
	// Only the user's own message waits; an agent is told the chat is busy.
	if t.From == nil && s.use.changing(id) {
		status, err := s.queue(id, t, picked)
		return status, false, err
	}
	how := opening{replace: replace, fork: starts}
	receipt, err := s.openSession(ctx, id, head, target, key, t, how)
	if errors.Is(err, store.ErrBoundary) {
		// A file changed since it was last read, as by the turn just ended or an
		// agent reopening its session. Nothing was sent: read it again, once.
		s.d.Sync.Once(ctx)
		receipt, err = s.openSession(ctx, id, head, target, key, t, how)
	}
	if t.From == nil && (errors.Is(err, chatswitch.ErrBusy) || errors.Is(err, agent.ErrReserving)) {
		status, err := s.queue(id, t, picked)
		return status, false, err
	}
	if err != nil {
		return agent.TurnStatus{}, false, err
	}
	return switchStatus(receipt, target)
}

// unwrittenHead is the chat's session when it was switched to but never wrote
// anything, so the next message tries it again; "" otherwise.
func (s *Service) unwrittenHead(id store.ChatID, active store.ChatSession) (store.ChatID, error) {
	if active.Position == 0 {
		return "", nil
	}
	empty, err := s.d.Cache.EmptyHead(id)
	if err != nil || !empty {
		return "", err
	}
	missing, err := s.d.Sync.MissingHead(active.Session)
	if err != nil || !missing {
		return "", err
	}
	return active.Session, nil
}

func switchStatus(r store.SwitchReceipt, target agent.Kind) (agent.TurnStatus, bool, error) {
	if r.Delivery != store.SwitchAccepted {
		return agent.TurnStatus{}, false, errkind.ErrUnavailable.Errorf("Delivery was not confirmed. Check the chat before sending again.")
	}
	return agent.TurnStatus{TurnID: r.TurnID, State: agent.StateRunning, Agent: target}, false, nil
}

func switchKey(id store.ChatID, target agent.Kind, key string, t Turn) (store.SwitchKey, error) {
	hash, err := idempotency.RequestHash(struct {
		Chat   store.ChatID
		Target agent.Kind
		Turn   Turn
	}{id, target, t})
	scope := "device:" + string(t.Device)
	if t.From != nil {
		scope = "chat:" + t.From.ChatID
	}
	return store.SwitchKey{Scope: scope, Key: key, Hash: hash}, err
}

// SwitchAgent changes provider only on an explicit pick (maySwitch).
func (s *Service) SwitchAgent(ctx context.Context, id store.ChatID, expected chatswitch.Head, target agent.Kind, key string, t Turn) (store.SwitchReceipt, error) {
	return s.openSession(ctx, id, expected, target, key, t, opening{})
}

// opening is how a session starts besides an ordinary switch to its agent.
type opening struct {
	// replace is a session that never wrote anything, tried again.
	replace store.ChatID
	// fork is a fork's first message; copied is the session copied for it,
	// empty to start a fresh one.
	fork   bool
	copied store.ChatID
	// queued is the turn it opens for when that waited in the chat's queue,
	// and turnID its id. The sender's right to it was settled as it was sent.
	queued *agent.TurnRequest
	turnID string
}

func (s *Service) openSession(ctx context.Context, id store.ChatID, expected chatswitch.Head, target agent.Kind, key string, t Turn, how opening) (result store.SwitchReceipt, err error) {
	replace := how.replace
	trace := ids.New()
	stage := "validation"
	begin := time.Now()
	if s.d.Log != nil {
		defer func() {
			s.d.Log.Debug("handoff: dispatch", "trace", trace, "stage", stage, "outcome", dispatchOutcome(err), "elapsed_ms", time.Since(begin).Milliseconds())
		}()
	}
	if how.queued == nil && !t.maySwitch() {
		return result, errkind.ErrDenied
	}
	if strings.TrimSpace(key) == "" {
		return result, errkind.ErrInvalid
	}
	// The key is for the turn as asked, as SendPicked looks it up.
	asked := t
	// A queued turn passed this check with its uploads, which are saved paths by now.
	if how.queued == nil {
		if err := s.checkIn(id, &t); err != nil {
			return result, err
		}
	}
	db := s.d.Cache
	assigned, err := db.ResolveChatID(id)
	if err != nil {
		return result, err
	}
	alias, err := db.ChatAlias(assigned)
	if err != nil {
		return result, err
	}
	k, err := switchKey(assigned, target, key, asked)
	if err != nil {
		return result, err
	}
	if err := s.use.begin(ctx, alias); err != nil {
		return result, err
	}
	defer s.use.end(alias)
	if saved, ok, err := db.SwitchReceipt(k); err != nil || ok {
		return saved, err
	}
	sender, ok := s.d.Sender.(switchSender)
	if !ok {
		return result, errkind.ErrUnavailable
	}
	ranges, err := db.ChatSessions(assigned)
	if err != nil {
		return result, err
	}
	info, err := db.Info(alias)
	if err != nil {
		return result, err
	}
	head := ranges[len(ranges)-1]
	now := chatswitch.State{Head: chatswitch.Head{Agent: head.Session.Kind(), Position: head.Position}, Status: info.Status, Queued: info.QueuedCount > 0,
		Background: sender.Delegating(head.Session.Kind(), head.Session.SessionID())}
	if how.queued != nil {
		// The queue is this turn and what follows it.
		now.Queued = false
		if now.Status == agent.ChatQueued {
			now.Status = agent.ChatIdle
		}
	}
	change, err := chatswitch.Decide(now, expected, target, true)
	if err != nil {
		return result, err
	}
	if replace != "" {
		if change || head.Session != replace {
			return result, chatswitch.ErrStale
		}
		if now.Status.Active() || now.Queued {
			return result, chatswitch.ErrBusy
		}
	} else if !change && !how.fork {
		return result, errkind.ErrInvalid
	}
	req := agent.TurnRequest{ChatID: string(alias), Cwd: info.CWD, Agent: target, Prompt: t.Prompt, Device: t.Device,
		Config: t.Config, Parent: string(info.ParentID)}
	send := sender.SendSwitch
	if how.queued == nil {
		if req.Attachments, err = agent.SaveUploads(t.Attachments); err != nil {
			return result, err
		}
	} else {
		queue, ok := s.d.Sender.(queueSender)
		if !ok {
			return result, errkind.ErrUnavailable
		}
		req.Attachments, req.App = how.queued.Attachments, how.queued.App
		send = func(ctx context.Context, req agent.TurnRequest, reserve agent.ReserveSession) (agent.TurnStatus, error) {
			return queue.SwitchQueued(ctx, how.turnID, req, reserve)
		}
	}
	stage = "read"
	started := time.Now()
	sources := ranges
	if how.copied != "" {
		sources = append(slices.Clone(ranges), store.ChatSession{Session: how.copied})
	}
	src, err := s.d.Sync.SwitchSources(ctx, sources, info.CWD)
	if err != nil {
		return result, err
	}
	resume := how.copied
	if change && !how.fork {
		resume = store.ReusableSession(ranges, target, info.CWD, src)
	}
	req.SessionID = resume.SessionID()
	stage = "prepare"
	req.Handoff, err = s.handoff(ranges, src, target, resume, replace != "", started, trace)
	if err != nil {
		return result, err
	}
	if resume == "" {
		release := s.d.Sync.HoldDiscovery(target, info.CWD)
		defer release()
	}
	stage = "open"
	_, err = send(ctx, req, func(sessionID, turnID string) error {
		stage = "reserve"
		if err := ctx.Err(); err != nil {
			return err
		}
		// Later than a fork made just now, whose divider goes before the
		// first row that is later than it.
		at := time.Now().Add(time.Millisecond)
		dest := store.ChatID(agent.ChatID(target, sessionID))
		attempt := store.SwitchAttempt{Key: k, TurnID: turnID, Resume: resume != "", ToModel: req.Config.Model, Fork: how.fork, Reserved: true}
		result = store.SwitchReceipt{ChatID: assigned, Position: head.Position, TurnID: turnID, Delivery: store.SwitchUnsent}
		if replace != "" {
			if dest != replace {
				missing, err := s.d.Sync.MissingHead(replace)
				if err != nil {
					return err
				}
				if !missing {
					return chatswitch.ErrStale
				}
			}
			if err := db.ReplaceEmptyHead(assigned, alias, head, dest, attempt); err != nil {
				return err
			}
		} else {
			if resume != "" {
				if dest != resume {
					return chatswitch.ErrStale
				}
				if err := s.d.Sync.CheckResume(dest, src[dest].Meta); err != nil {
					return err
				}
			} else {
				if _, exists := src[dest]; exists {
					return chatswitch.ErrStale
				}
				src[dest] = store.Entry{Meta: session.Meta{Agent: target, ID: sessionID, Cwd: info.CWD, UpdatedAt: at}}
			}
			// The new agent took a while to open, and the old one may have
			// gone back to work by itself meanwhile.
			if sender.Delegating(head.Session.Kind(), head.Session.SessionID()) {
				return chatswitch.ErrBusy
			}
			if err := db.CommitSwitch(assigned, expected, dest, at, src, &attempt); err != nil {
				return err
			}
			result.Position++
		}
		var markErr error
		result, markErr = db.AdvanceSwitch(k, result, store.SwitchUncertain)
		return markErr
	})
	if result.Delivery != store.SwitchUncertain {
		return result, err
	}
	if err != nil {
		// A rejected enqueue cannot have started the adapter.
		unsent, saveErr := db.AdvanceSwitch(k, result, store.SwitchUnsent)
		return unsent, errors.Join(err, saveErr)
	}
	if info.ResolvedAt != nil {
		_ = db.SetResolved(alias, false, time.Now())
	}
	stage = "accept"
	return db.AdvanceSwitch(k, result, store.SwitchAccepted)
}
