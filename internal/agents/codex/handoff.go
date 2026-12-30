package codex

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/agent"
)

// The rollout parser excludes whole external context items. Never elevate
// quoted conversation to developer instructions or mix it into user input.
func (s *liveSession) inject(ctx context.Context, h *agent.Handoff) error {
	if h == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	const tag = "external_repogo_handoff"
	text := "<" + tag + ">\n" + strings.ReplaceAll(h.Take(false), "<", "&lt;") + "\n</" + tag + ">"
	if err := s.client.InjectText(ctx, s.id, text); err != nil {
		h.Observe("thread/inject_items", "failed")
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("Codex could not accept the handoff. The prompt was not sent.")
	}
	h.Observe("thread/inject_items", "accepted")
	return nil
}
