package chatswitch

import (
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/agent"
)

func TestDetectFork(t *testing.T) {
	claude, codex, grok := agent.KindClaude, agent.KindCodex, agent.KindGrok
	for _, tc := range []struct {
		name   string
		target agent.Kind
		visits []agent.Kind
		want   ForkFlow
		reason string
	}{
		{"one agent", claude, []agent.Kind{claude}, ForkOnly, "only agent"},
		{"handed to it", codex, []agent.Kind{claude, codex}, ForkCurrent, "has the chat now"},
		{"came back", claude, []agent.Kind{claude, codex, claude}, ForkCurrent, "has the chat now"},
		{"left", claude, []agent.Kind{claude, codex, grok}, ForkReturning, "grok has it now"},
		{"never here", grok, []agent.Kind{claude, codex}, ForkNew, "never in the chat"},
		{"never here, one agent", grok, []agent.Kind{claude}, ForkNew, "never in the chat"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, reason := DetectFork(tc.target, tc.visits); got != tc.want || !strings.Contains(reason, tc.reason) {
				t.Fatalf("%s: %q", got, reason)
			}
		})
	}
}
