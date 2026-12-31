package claude

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/claudecode"
)

func TestPermissionChoicesAndEffects(t *testing.T) {
	cases := []struct{ name, tool, input, suggestion, want string }{
		{"shell", "Bash", `{"command":"git status"}`, `{"type":"addRules","destination":"localSettings","behavior":"allow","rules":[{"toolName":"Bash","ruleContent":"git:*"}]}`, "Yes, and don't ask again for git commands"},
		{"edits", "Write", `{"file_path":"/project/file"}`, `{"type":"setMode","destination":"session","mode":"acceptEdits"}`, "Yes, allow all edits during this session"},
		{"read", "Read", `{"file_path":"/project/file"}`, `{"type":"addRules","destination":"session","behavior":"allow","rules":[{"toolName":"Read"}]}`, "Yes, during this session"},
		{"web", "WebFetch", `{"url":"https://example.com/path"}`, "", "Yes, and don't ask again for example.com"},
		{"mcp", "mcp__example__read", `{}`, `{"type":"addRules","destination":"session","behavior":"allow","rules":[{"toolName":"mcp__example__read"}]}`, "Yes, and don't ask again for mcp__example__read commands"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := claudecode.PermissionRequest{ToolName: tc.tool, Input: json.RawMessage(tc.input)}
			if tc.suggestion != "" {
				p.Suggestions = []json.RawMessage{json.RawMessage(tc.suggestion)}
			}
			options, updates := permissionOptions(p, "/project")
			if len(options) != 3 || options[1].Name != tc.want || len(updates["allow-with-updates"]) != 1 {
				t.Fatalf("options %#v, updates %#v", options, updates)
			}
			p.SuppressAlwaysAllow = true
			p.DefaultToNo = true
			options, _ = permissionOptions(p, "/project")
			if len(options) != 2 || options[0].OptionID != "reject" {
				t.Fatal(options)
			}
		})
	}
}

func TestPermissionRejectsUnrelatedOrMalformedSuggestions(t *testing.T) {
	for _, raw := range []string{
		`{"type":"addRules","destination":"localSettings","behavior":"allow","rules":[{"toolName":"Write","ruleContent":"/**"}]}`,
		`{"type":"setMode","destination":"session","mode":"bypassPermissions"}`,
		`{"type":"addRules","destination":"invented","behavior":"allow","rules":[{"toolName":"Bash","ruleContent":"ls:*"}]}`,
	} {
		options, _ := permissionOptions(claudecode.PermissionRequest{ToolName: "Bash", Suggestions: []json.RawMessage{json.RawMessage(raw)}}, "/project")
		if len(options) != 2 {
			t.Fatal(options)
		}
	}
}

func TestElicitationAssignsHostCallID(t *testing.T) {
	s, _, _ := boundSession(t)
	s.turnCtx = t.Context()
	var callID string
	s.io.Ask = func(_ context.Context, a agent.Approval) (json.RawMessage, error) {
		callID = a.CallID
		return json.RawMessage(`{"name":"demo"}`), nil
	}
	result, err := s.elicitation(t.Context(), claudecode.ElicitationRequest{
		Message: "Name?", Schema: json.RawMessage(`{"properties":{"name":{"type":"string"}}}`),
	})
	if err != nil || result.Action != "accept" || len(callID) != 32 {
		t.Fatalf("elicitation call %q: %+v, %v", callID, result, err)
	}
}

func TestAskUserQuestionAnswers(t *testing.T) {
	s, _, _ := boundSession(t)
	s.turnCtx = t.Context()
	s.io.Ask = func(_ context.Context, a agent.Approval) (json.RawMessage, error) {
		if a.CallID != "ask" || len(a.Questions) != 2 || a.Questions[0].CustomID != "question_0_custom" {
			t.Fatal(a)
		}
		return json.RawMessage(`{"question_0":"One","question_0_custom":"a note","question_1":["A, B"],"question_1_custom":"C"}`), nil
	}
	result, err := s.respond(t.Context(), claudecode.PermissionRequest{ToolName: "AskUserQuestion", ToolUseID: "ask", Input: json.RawMessage(`{"questions":[{"question":"First?","options":[{"label":"One"}]},{"question":"Second?","multiSelect":true,"options":[{"label":"A, B"}]}]}`)})
	if err != nil {
		t.Fatal(err)
	}
	var input struct {
		Answers     map[string]string `json:"answers"`
		Annotations map[string]struct {
			Notes string `json:"notes"`
		} `json:"annotations"`
	}
	if err = json.Unmarshal(result.UpdatedInput, &input); err != nil {
		t.Fatal(err)
	}
	if input.Answers["First?"] != "One" || input.Annotations["First?"].Notes != "a note" || input.Answers["Second?"] != `"A, B", C` {
		t.Fatal(string(result.UpdatedInput))
	}
}

func TestApprovalOnlyAcceptsOfferedOption(t *testing.T) {
	s, _, _ := boundSession(t)
	s.turnCtx = t.Context()
	s.io.Ask = func(context.Context, agent.Approval) (json.RawMessage, error) {
		return json.RawMessage(`"allow-with-updates"`), nil
	}
	_, err := s.respond(t.Context(), claudecode.PermissionRequest{ToolName: "Bash", Input: json.RawMessage(`{}`)})
	if err == nil {
		t.Fatal("accepted an option not offered")
	}
}

// A phone's card shows only the title, so it says what will run: not the
// tool's name, and not Claude's own description of the command.
func TestAnApprovalNamesWhatWillRun(t *testing.T) {
	for _, tc := range []struct{ tool, input, want string }{
		{"Bash", `{"command":"git clean -fd","description":"Check project status"}`, "git clean -fd"},
		{"Write", `{"file_path":"/project/src/a.go","content":"x"}`, "Editing a.go"},
		{"mcp__linear__create_issue", `{"title":"Bug"}`, "Create issue · linear"},
	} {
		s, _, _ := boundSession(t)
		s.turnCtx = t.Context()
		var asked agent.Approval
		s.io.Ask = func(_ context.Context, a agent.Approval) (json.RawMessage, error) {
			asked = a
			return json.RawMessage(`"allow-once"`), nil
		}
		result, err := s.respond(t.Context(), claudecode.PermissionRequest{ToolName: tc.tool, ToolUseID: "c", Input: json.RawMessage(tc.input)})
		if err != nil || result.Behavior != "allow" {
			t.Fatalf("%s: %+v, %v", tc.tool, result, err)
		}
		if asked.Title != tc.want || string(asked.Input) != tc.input {
			t.Errorf("%s: %q with %s, want %q", tc.tool, asked.Title, asked.Input, tc.want)
		}
	}
}

func TestExitPlanOptionsRespectBypassAndModel(t *testing.T) {
	s, _, _ := boundSession(t)
	s.allowBypass = true
	s.prePlanMode = "bypassPermissions"
	s.lastModel = "sonnet"
	s.catalog.Models = []claudecode.Model{{Value: "sonnet", SupportsAutoMode: false}}
	options, updates := s.exitPlanOptions(claudecode.PermissionRequest{})
	if options[0].OptionID != "exit-plan-bypass" || !strings.Contains(string(updates["exit-plan-auto"][0]), "acceptEdits") {
		t.Fatalf("%#v %#v", options, updates)
	}
	s.allowBypass = false
	options, _ = s.exitPlanOptions(claudecode.PermissionRequest{})
	if slices.ContainsFunc(options, func(o agent.ApprovalOption) bool { return o.OptionID == "exit-plan-bypass" }) {
		t.Fatal(options)
	}
}

func TestOwnToolUsesBoundSession(t *testing.T) {
	s, _, _ := boundSession(t)
	s.io.Ask = func(context.Context, agent.Approval) (json.RawMessage, error) {
		t.Fatal("asked about own tool")
		return nil, nil
	}
	result, err := s.respond(t.Context(), claudecode.PermissionRequest{ToolName: "mcp__repogo__browser", Input: json.RawMessage(`{}`), ToolUseID: "own"})
	if err != nil || result.Behavior != "allow" {
		t.Fatalf("%#v %v", result, err)
	}
}

func TestDiagnosticsRedactCommonCredentials(t *testing.T) {
	out := diagnosticStderr("failure: api_key=example-secret Authorization: Bearer abc-def sk-ant-example")
	for _, secret := range []string{"example-secret", "abc-def", "sk-ant-example"} {
		if strings.Contains(out, secret) {
			t.Fatalf("unredacted credential")
		}
	}
	if !strings.Contains(out, "failure") {
		t.Fatal("lost diagnostic")
	}
}

// RepoGo's tools see the mode Claude is in now: a plan approved mid-turn
// leaves plan, and a turn Claude never changed keeps its settings.
func TestLiveConfig(t *testing.T) {
	start := agent.TurnConfig{PermissionMode: agent.PermissionFullAccess, Mode: "plan"}
	if got := liveConfig(start, "plan"); got.Mode != "plan" || got.PermissionMode != agent.PermissionFullAccess {
		t.Fatalf("planning: %+v", got)
	}
	if got := liveConfig(start, "acceptEdits"); got.Mode != "agent" || got.PermissionMode != agent.PermissionAutoAcceptEdits {
		t.Fatalf("plan approved with auto mode: %+v", got)
	}
	if got := liveConfig(start, ""); got != start {
		t.Fatalf("no mode set: %+v", got)
	}
}
