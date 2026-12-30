package acp

import "github.com/repogoapp/host/internal/agent"

// The ACP transcript records the original prompt. Only the outgoing
// session/prompt carries the separate context block.
func handoffBlocks(h *agent.Handoff, replay bool) []contentBlock {
	if h == nil {
		return nil
	}
	return []contentBlock{{Type: "text", Text: h.Take(replay) + "\n\n"}}
}
