package chat

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/ids"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
)

// Forked is a new chat and the turn sent into it, if any. SendErr is why the
// message didn't go: the chat is there all the same, to send into again.
type Forked struct {
	ChatID  store.ChatID
	Turn    agent.TurnStatus
	SendErr error
}

// ForkTo is how a copy differs from its original. The zero value is a whole
// copy, with the same agent in the same folder.
type ForkTo struct {
	// Agent goes on with the copy; empty is the one it ends on.
	Agent agent.Kind
	// After is the last turn the copy keeps; empty is the chat as it stands.
	After string
	// Cwd is the project folder the copy runs in; empty is the original's.
	Cwd string
}

// Fork copies a chat into a new one, leaving the original and its running turn
// alone, then sends t into the copy. An empty t of the user's only copies, and
// the copy waits with t's settings.
func (s *Service) Fork(ctx context.Context, id store.ChatID, by device.ID, t Turn, to ForkTo) (Forked, error) {
	id, err := s.ChatAlias(id)
	if err != nil {
		return Forked{}, err
	}
	if err := s.use.enter(id); err != nil {
		return Forked{}, err
	}
	defer s.use.leave(id)
	if t.From != nil || !t.Empty() {
		if err := s.checkIn(id, &t); err != nil {
			return Forked{}, err
		}
	}
	from, err := s.forking(id, by, to)
	if err != nil {
		return Forked{}, err
	}
	target := cmp.Or(to.Agent, from.owner())
	flow, reason := chatswitch.DetectFork(target, from.visits)
	if target == from.owner() {
		if from.session() == "" {
			err = errors.New("no session of its own has this part of the chat")
		} else {
			s.logFork(id, flow, reason)
			var copied store.ChatID
			if copied, err = s.copySession(ctx, from); err == nil {
				return s.openCopy(from, copied, t)
			}
			// Its CLI may only tell that it can't fork, or not at this turn,
			// when it's asked to.
			if from.at.Whole() && !errors.Is(err, errkind.ErrUnavailable) {
				return Forked{}, err
			}
		}
		flow, reason = chatswitch.ForkNew, string(target)+" can't fork its session: "+err.Error()
		if t.Empty() {
			// Its first message opens a session for whichever agent it goes to.
			s.logFork(id, flow, reason)
			waiting, err := s.startFork(ctx, from, t)
			return Forked{ChatID: waiting}, err
		}
	}
	// Refused before anything is made, so a pick that can't run leaves no stray chat.
	if err := s.mayStartFork(t); err != nil {
		return Forked{}, err
	}
	var copied store.ChatID
	if flow == chatswitch.ForkReturning {
		// Until the copy is part of the fork, a sweep would list it as a chat.
		defer s.d.Sync.HoldDiscovery(target, from.cwd)()
		if copied, err = s.copyLastVisit(ctx, from, target); err != nil {
			if ctx.Err() != nil {
				return Forked{}, err
			}
			flow, reason = chatswitch.ForkNew, string(target)+" can't go on from its earlier session: "+err.Error()
		}
	}
	s.logFork(id, flow, reason)
	return s.forkTo(ctx, from, target, copied, t)
}

// forking is the chat a fork is made of, as it was found, up to where the
// fork ends.
type forking struct {
	id, assigned store.ChatID
	at           store.ForkPoint
	visits       []agent.Kind
	ranges       []store.ChatSession
	info         store.Chat
	by           device.ID
	// cwd is where the fork runs; info.CWD is where the chat does.
	cwd string
}

func (s *Service) forking(id store.ChatID, by device.ID, to ForkTo) (forking, error) {
	f := forking{id: id, by: by}
	var err error
	if f.assigned, err = s.d.Cache.ResolveChatID(id); err != nil {
		return f, err
	}
	if f.ranges, err = s.d.Cache.ChatSessions(f.assigned); err != nil {
		return f, err
	}
	if f.info, err = s.d.Cache.Info(id); err != nil {
		return f, err
	}
	f.cwd = f.info.CWD
	if to.Cwd != "" {
		if f.cwd, err = s.d.Files.Contain(to.Cwd); err != nil {
			return f, err
		}
	}
	if f.at, err = s.d.Cache.ForkPoint(f.assigned, to.After); err != nil {
		return f, err
	}
	all := store.Visits(f.ranges)
	f.visits, f.ranges = all[:f.at.Visits], f.ranges[:f.at.Range+1]
	if len(f.visits) < len(all) {
		// The row's model is a later agent's.
		f.info.Model = ""
	}
	return f, nil
}

// owner is the agent the fork's history ends on.
func (f forking) owner() agent.Kind { return f.visits[len(f.visits)-1] }

// session is the owner's, empty when only RepoGo has its part of the chat.
func (f forking) session() store.ChatID {
	if len(f.ranges) == 0 {
		return ""
	}
	return f.ranges[len(f.ranges)-1].Session
}

func (f forking) event() store.ForkEvent {
	return store.ForkEvent{FromChat: f.id, MidReply: f.at.Whole() && f.info.Status.Active()}
}

// settings are what the fork starts with: t's, else the chat's own.
func (f forking) settings(t Turn) session.Settings {
	s := session.SettingsOf(t.Config).Or(session.Settings{PermissionMode: agent.PermissionMode(f.info.PermissionMode),
		Mode: f.info.Mode, ReasoningLevel: f.info.ReasoningLevel, FastMode: f.info.FastMode})
	if f.owner() != agent.Kind(f.info.Agent) {
		// They are a later agent's.
		s.ReasoningLevel, s.FastMode = "", nil
	}
	return s
}

func (s *Service) logFork(id store.ChatID, flow chatswitch.ForkFlow, reason string) {
	if s.d.Log != nil {
		s.d.Log.Info("fork: detected", "chat", string(id), "flow", string(flow), "reason", reason)
	}
}

// mayStartFork is whether t can carry a chat to an agent that has to be told
// about it: the note goes with a message, from someone who may pick agents.
func (s *Service) mayStartFork(t Turn) error {
	if t.Empty() {
		return fmt.Errorf("%w: a picked agent needs a message", errkind.ErrInvalid)
	}
	if !t.maySwitch() {
		return errkind.ErrDenied
	}
	if _, ok := s.d.Sender.(switchSender); !ok {
		return errkind.ErrUnavailable
	}
	return nil
}

// openCopy makes copied, a session copied from the one the chat was in, a
// chat to send into.
func (s *Service) openCopy(from forking, copied store.ChatID, t Turn) (Forked, error) {
	out := Forked{ChatID: copied}
	// Without it the copy could run with a broader permission than the chat's.
	if err := s.d.Cache.RecordFork(out.ChatID, from.event(), from.settings(t), from.at, time.Now()); err != nil {
		return Forked{}, err
	}
	// Reads the copy in now, so the chat opens with its messages.
	if err := s.d.Sync.ImportCopy(out.ChatID); err != nil {
		return Forked{}, fmt.Errorf("read the forked chat: %w", err)
	}
	// Fail-soft: the chat keeps the title it was copied with.
	_ = s.setTitle(out.ChatID, forkTitle(from.info.Title))
	// A copy made mid-turn has a turn nothing will finish.
	_, _ = s.d.Cache.Interrupt(out.ChatID, time.Now())
	if !t.Empty() {
		out.Turn, out.SendErr = s.Send(out.ChatID, t)
	}
	return out, nil
}

// copyLastVisit forks the session target left the chat in, if nothing was
// added to it since: it remembers the chat up to there.
func (s *Service) copyLastVisit(ctx context.Context, from forking, target agent.Kind) (store.ChatID, error) {
	at := -1
	for i, r := range from.ranges {
		if r.Session.Kind() == target && !r.Placeholder() {
			at = i
		}
	}
	if at < 0 {
		// Its session is the original's, whose later work isn't this chat's.
		return "", errors.New("it left before this chat was forked")
	}
	src, err := s.d.Sync.SwitchSources(ctx, from.ranges[at:at+1], from.info.CWD)
	if err != nil {
		return "", err
	}
	left := store.ReusableSession(from.ranges, target, from.info.CWD, src)
	if left == "" {
		return "", errors.New("the session changed since it left")
	}
	copied, err := s.forkSession(ctx, from, left, "")
	if err != nil {
		return "", err
	}
	if err = s.d.Sync.CheckCopy(copied, src[left]); err != nil {
		return "", errors.Join(err, s.dropCopy(copied))
	}
	return copied, nil
}

// forkSession copies one agent's session, whole or up to the turn after.
func (s *Service) forkSession(ctx context.Context, from forking, session store.ChatID, after string) (store.ChatID, error) {
	kind := session.Kind()
	sessionID, err := s.d.Sender.Fork(ctx, kind, agent.ForkRequest{SessionID: session.SessionID(), Cwd: from.cwd, Moved: from.cwd != from.info.CWD,
		Device: from.by, AfterTurn: after})
	if err != nil {
		return "", err
	}
	return store.ChatID(agent.ChatID(kind, sessionID)), nil
}

// dropCopy removes a copied session no chat took.
func (s *Service) dropCopy(copied store.ChatID) error {
	return s.d.Transcripts.Delete(copied.Kind(), copied.SessionID())
}

// forkTo makes a chat with all of from's history and hands it to target with
// t: in copied, a session that remembers part of it, or a fresh one.
func (s *Service) forkTo(ctx context.Context, from forking, target agent.Kind, copied store.ChatID, t Turn) (Forked, error) {
	id, err := s.startFork(ctx, from, t)
	if err == nil {
		var receipt store.SwitchReceipt
		receipt, err = s.openSession(ctx, id, chatswitch.Head{Agent: id.Kind()}, target, ids.New(), t, opening{fork: true, copied: copied})
		if err == nil || receipt.Position > 0 {
			// The agent has the chat, whatever became of the message.
			out := Forked{ChatID: id, SendErr: err}
			if err == nil {
				out.Turn, _, out.SendErr = switchStatus(receipt, target)
			}
			return out, nil
		}
		err = errors.Join(err, s.d.Cache.Delete(id))
	}
	if copied != "" {
		err = errors.Join(err, s.dropCopy(copied))
	}
	return Forked{}, err
}

// startFork makes a chat with all of from's history and no session yet.
func (s *Service) startFork(ctx context.Context, from forking, t Turn) (store.ChatID, error) {
	// A reply still being written has rows the cache lacks.
	s.d.Sync.Once(ctx)
	h, err := s.d.Cache.WholeHistory(from.assigned, from.at)
	if err != nil {
		return "", err
	}
	like := session.Meta{Agent: from.owner(), Cwd: from.cwd, Title: forkTitle(from.info.Title), Model: from.info.Model, Settings: from.settings(t)}
	return s.d.Cache.StartFork(h, like, from.event(), from.at, time.Now())
}

// copySession forks the session from ends in, up to where from does, and
// saves what the copy lacks of the chat, if anything.
func (s *Service) copySession(ctx context.Context, from forking) (store.ChatID, error) {
	original := from.session()
	earlier, err := s.d.Cache.EarlierHistory(from.assigned, from.at)
	if err != nil {
		return "", err
	}
	if earlier != nil || !from.at.Whole() {
		defer s.d.Sync.HoldDiscovery(original.Kind(), from.cwd)()
	}
	copied, err := s.forkSession(ctx, from, original, from.at.Turn)
	if err != nil {
		return "", err
	}
	if !from.at.Whole() {
		err = s.d.Sync.CheckCut(original, copied, from.at.Events)
	}
	if err == nil && earlier != nil {
		err = s.d.Sync.SaveFork(original, copied, earlier)
	}
	if err != nil {
		// It would open as a chat cut short, or in the wrong place.
		return "", errors.Join(fmt.Errorf("save the fork's history: %w", err), s.dropCopy(copied))
	}
	return copied, nil
}

// forkSuffix tells a fork from its original in the chat list, as Claude's
// own forks are named.
const forkSuffix = " (fork)"

// forkTitle is title marked as a fork once, cut to fit.
func forkTitle(title string) string {
	title = strings.TrimSuffix(collapseTitle(title), forkSuffix)
	if runes := []rune(title); len(runes) > titleMaxRunes-len(forkSuffix) {
		title = strings.TrimSpace(string(runes[:titleMaxRunes-len(forkSuffix)]))
	}
	return title + forkSuffix
}
