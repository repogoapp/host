package chat

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/store"
)

// Forked is a new chat and the turn sent into it, if any. SendErr is why the
// message didn't go: the chat is there all the same, to send into again.
type Forked struct {
	ChatID  store.ChatID
	Turn    agent.TurnStatus
	SendErr error
}

// Fork copies a chat as it stands into a new one, leaving the original and
// its running turn alone, then sends t into the copy; nil only copies.
func (s *Service) Fork(ctx context.Context, id store.ChatID, by device.ID, t *Turn) (Forked, error) {
	if t != nil {
		if err := t.check(); err != nil {
			return Forked{}, err
		}
	}
	info, err := s.d.Cache.Info(id)
	if err != nil {
		return Forked{}, err
	}
	kind := agent.Kind(info.Agent)
	sessionID, err := s.d.Sender.Fork(ctx, kind, agent.ForkRequest{SessionID: id.SessionID(), Cwd: info.CWD, Device: by})
	if err != nil {
		return Forked{}, err
	}
	out := Forked{ChatID: store.ChatID(agent.ChatID(kind, sessionID))}
	// Fail-soft: without it the copy only doesn't say where it began.
	_ = s.d.Cache.RecordFork(out.ChatID, store.ForkEvent{FromChat: id, MidReply: info.Status.Active()}, time.Now())

	// Reads the copy in now, so the chat opens with its messages.
	s.d.Sync.Once(ctx)
	if _, err := s.d.Cache.Info(out.ChatID); err != nil {
		return Forked{}, fmt.Errorf("read the forked chat: %w", err)
	}
	// Fail-soft: the chat keeps the title it was copied with.
	_ = s.setTitle(out.ChatID, forkTitle(info.Title))
	// A copy made mid-turn has a turn nothing will finish.
	_, _ = s.d.Cache.Interrupt(out.ChatID, time.Now())
	if t != nil {
		out.Turn, out.SendErr = s.Send(out.ChatID, *t)
	}
	return out, nil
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
