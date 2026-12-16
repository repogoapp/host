package repogomcp

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/rpc"
)

// askFirst puts a host method's question (rpc.Asks) to the user before an
// agent's call runs it, as a plugin's approve is: the user's to answer in
// every permission mode. ok is whether to go ahead; otherwise result says why not.
func askFirst(turn agent.RunningTurn, def rpc.ToolDef, args json.RawMessage) (result toolResult, ok bool) {
	if def.Asks == "" {
		return toolResult{}, true
	}
	question := fillParams(def.Asks, args)
	if turn.Config.Mode == "plan" {
		return failed("RepoGo: this chat is in plan mode, and " + def.Method + " changes things on the Mac. " +
			"Put it in the plan; it can run once the user leaves plan mode."), false
	}
	if turn.Ask == nil {
		return failed(def.Method + " asks the user first (\"" + question + "\"), and this chat can't ask, so it didn't run."), false
	}
	outcome := approve(turn, def.Method, args, question)
	if outcome == approveYes {
		return toolResult{}, true
	}
	if turn.OutsideApp {
		return outsideOutcome(outcome, nil, def.Method, question), false
	}
	switch outcome {
	case approveNo:
		return failed("The user declined " + def.Method + " (\"" + question + "\"). It didn't run; don't call it again unless they ask."), false
	case approveTimedOut:
		return failed("Timed out waiting for approval: " + def.Method + " (\"" + question + "\") didn't run. " +
			"Don't call it again on your own; ask the user first."), false
	default:
		return failed("Nobody answered " + def.Method + "'s question (\"" + question + "\"), so it didn't run."), false
	}
}

// fillParams writes each {{param}} in question with that param's value.
func fillParams(question string, args json.RawMessage) string {
	var params map[string]any
	if json.Unmarshal(args, &params) != nil {
		return question
	}
	for name, v := range params {
		question = strings.ReplaceAll(question, "{{"+name+"}}", fmt.Sprint(v))
	}
	return question
}
