package chatswitch

import (
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/errkind"
)

func TestDecide(t *testing.T) {
	h := Head{Agent: agent.KindClaude, Position: 2}
	idle := State{Head: h, Status: agent.ChatCompleted}
	check := func(now State, expected Head, target agent.Kind, explicit, want bool, wantErr error) {
		t.Helper()
		if got, err := Decide(now, expected, target, explicit); got != want || err != wantErr {
			t.Fatalf("state %+v, expected %+v, target %q: %v, %v", now, expected, target, got, err)
		}
	}
	check(idle, h, agent.KindCodex, true, true, nil)
	check(idle, h, agent.KindCodex, false, false, ErrImplicit)
	check(idle, h, "", true, false, errkind.ErrInvalid)
	check(idle, Head{Agent: h.Agent}, agent.KindCodex, true, false, ErrStale)
	check(idle, Head{Agent: agent.KindCodex, Position: 2}, h.Agent, true, false, ErrStale)
	for _, s := range []State{{Head: h, Queued: true}, {Head: h, Background: true}, {Head: h, Status: agent.ChatWorking},
		{Head: h, Status: agent.ChatQueued}, {Head: h, Status: agent.ChatAwaitingApproval}, {Head: h, Status: agent.ChatAwaitingUser}} {
		check(s, h, agent.KindCodex, true, false, ErrBusy)
		check(s, h, h.Agent, false, false, nil)
	}
}
