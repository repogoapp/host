package chatswitch

import (
	"slices"

	"github.com/repogoapp/host/internal/agent"
)

// ForkFlow is where a fork's agent stands with the chat it copies.
type ForkFlow string

const (
	// ForkOnly is the only agent the chat has had: its session is the chat.
	ForkOnly ForkFlow = "only"
	// ForkCurrent has the chat now, after other agents: its session lacks
	// what came before its last visit.
	ForkCurrent ForkFlow = "current"
	// ForkReturning had the chat and left: it has to be told what it missed.
	ForkReturning ForkFlow = "returning"
	// ForkNew was never in the chat: it has to be told all of it.
	ForkNew ForkFlow = "new"
)

// DetectFork is target's flow and why, for the log. visits are the agents
// that had the chat, in order; the last has it now.
func DetectFork(target agent.Kind, visits []agent.Kind) (ForkFlow, string) {
	if len(visits) == 0 {
		return ForkNew, "the chat has had no agent"
	}
	now := visits[len(visits)-1]
	others := slices.ContainsFunc(visits, func(k agent.Kind) bool { return k != target })
	switch {
	case !others && len(visits) == 1:
		return ForkOnly, string(target) + " is the chat's only agent"
	case now == target:
		return ForkCurrent, string(target) + " has the chat now, after a handoff"
	case slices.Contains(visits, target):
		return ForkReturning, string(target) + " was in the chat and handed it off; " + string(now) + " has it now"
	}
	return ForkNew, string(target) + " was never in the chat; " + string(now) + " has it now"
}
