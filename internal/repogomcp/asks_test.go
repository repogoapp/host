package repogomcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/rpc"
)

// A method that asks puts its question, params filled in, to the user in
// full access too, and runs only on their yes.
func TestAskFirst(t *testing.T) {
	def := rpc.ToolDef{Method: "assistants.start", Asks: "Start {{id}} listening on the Mac?"}
	args := json.RawMessage(`{"id": "skydive"}`)
	answering := func(pick string, asked *string) agent.RunningTurn {
		turn := turnIn(t)
		turn.Config = agent.TurnConfig{PermissionMode: agent.PermissionFullAccess}
		turn.Ask = func(_ context.Context, a agent.Approval) (json.RawMessage, error) {
			*asked = a.Title
			return json.Marshal(pick)
		}
		return turn
	}

	var asked string
	if _, ok := askFirst(answering(approveYesID, &asked), def, args); !ok || asked != "Start skydive listening on the Mac?" {
		t.Errorf("yes: ok %t, asked %q", ok, asked)
	}
	if got, ok := askFirst(answering(approveNoID, &asked), def, args); ok || !strings.Contains(got.Content[0].Text, "declined") {
		t.Errorf("no: ok %t, %+v", ok, got)
	}
	if _, ok := askFirst(answering(approveNoID, &asked), rpc.ToolDef{Method: "assistants.stop"}, args); !ok {
		t.Error("a method that doesn't ask was held")
	}
	plan := answering(approveYesID, &asked)
	plan.Config.Mode = "plan"
	if _, ok := askFirst(plan, def, args); ok {
		t.Error("ran in plan mode")
	}
	silent := turnIn(t)
	silent.Config.Mode = ""
	if _, ok := askFirst(silent, def, args); ok {
		t.Error("ran in a chat that can't ask")
	}
}
