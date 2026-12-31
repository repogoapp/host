package acp

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/toollabel"
)

func TestToolRowIsTheAgentsTitleWithAKindForItsInput(t *testing.T) {
	p := &Provider{}
	for _, c := range []struct {
		title, input string
		kind         toollabel.Kind
	}{
		{"Search Tesla news", `{"query":"Tesla news"}`, toollabel.KindSearch},
		{"Run npm cache clean", `{"command":"npm cache clean --force"}`, toollabel.KindShell},
		{"Fetch the page", `{"url":"https://eve.dev"}`, toollabel.KindWeb},
		{"Roll dice", `{"count":2}`, toollabel.KindTool},
	} {
		row := p.ToolRow(agent.ToolCall{Name: c.title, Input: json.RawMessage(c.input)})
		if row.Name != c.title || row.Kind != c.kind || row.Labels == nil || row.Labels.Completed != c.title {
			t.Fatalf("%s: %+v %+v", c.title, row, row.Labels)
		}
	}
	if row := p.ToolRow(agent.ToolCall{}); row.Name != "" {
		t.Fatalf("unnamed call labeled: %+v", row)
	}
}

// An approval says what runs, not how the agent described it, and shows all
// the agent sent with the path the apps look for.
func TestAnApprovalIsReadAsItsCallsRow(t *testing.T) {
	var asked agent.Approval
	io := agent.TurnIO{Emit: func(agent.Event) {}, Ask: func(_ context.Context, a agent.Approval) (json.RawMessage, error) {
		asked = a
		return json.RawMessage(`"yes"`), nil
	}}
	turn := turnState{io: io, file: &transcript{path: filepath.Join(t.TempDir(), "chat.jsonl")}, tools: map[string]*toolState{},
		read: func(call agent.ToolCall) (Tool, bool) {
			line := toollabel.New(toollabel.KindMCP, "Tidy up", "Tidy up", "")
			return Tool{Name: "mcp__files__delete_all", Label: line, Args: map[string]any{"path": "/w"}}, true
		}}
	name := "delete_all"
	picked, ok := turn.permission(t.Context(), permissionParams{
		ToolCall: update{ToolCallID: "c", Name: &name, RawInput: json.RawMessage(`{"Dir":"/w"}`)},
		Options:  []permissionOption{{OptionID: "yes", Name: "Allow", Kind: "allow_once"}},
	})
	if !ok || picked != "yes" || asked.Title != "Delete all · files" || string(asked.Input) != `{"Dir":"/w","path":"/w"}` {
		t.Fatalf("%q %v %+v %s", picked, ok, asked, asked.Input)
	}
}

// The agent's description of a command isn't what the user is asked about.
func TestACommandsApprovalIsNotTitledByTheAgent(t *testing.T) {
	args := map[string]any{"command": "git clean -fd", "description": "Check project status"}
	tool := Tool{Name: "Bash", Label: toollabel.Shell(args), Args: args}
	if got := toollabel.Asked(tool.Name, tool.Args, tool.Label); got != "git clean -fd" {
		t.Errorf("title %q", got)
	}
	if got := string(tool.askedInput(json.RawMessage(`{"CommandLine":"git clean -fd","Id":9007199254740993}`))); got != `{"CommandLine":"git clean -fd","Id":9007199254740993,"command":"git clean -fd"}` {
		t.Errorf("input %s", got)
	}
	if got := string(tool.askedInput(json.RawMessage(`"git status"`))); got != `"git status"` {
		t.Errorf("text input %s", got)
	}
}

// A turn's own yes lasts for the one call, so the next turn's permission mode
// still decides.
func TestAnUnaskedCallIsAllowedOnce(t *testing.T) {
	always := permissionOption{OptionID: "always", Kind: "allow_always"}
	for want, options := range map[string][]permissionOption{
		"once":   {always, {OptionID: "once", Kind: "allow_once"}},
		"always": {{OptionID: "no", Kind: "reject_once"}, always},
	} {
		turn := turnState{io: agent.TurnIO{Emit: func(agent.Event) {}}, file: &transcript{path: filepath.Join(t.TempDir(), "chat.jsonl")},
			tools: map[string]*toolState{}, allows: func(string) bool { return true }}
		if got, ok := turn.permission(t.Context(), permissionParams{ToolCall: update{ToolCallID: "c"}, Options: options}); !ok || got != want {
			t.Errorf("answered %q %v, want %q", got, ok, want)
		}
	}
}

// Every agent's one-time answers read Yes and No, with Yes first: grok sends
// "don't ask again" ahead of it. The lasting ones keep the words that say what
// they cover, and every id goes back as the agent sent it.
func TestApprovalOptionsPutAPlainYesFirst(t *testing.T) {
	for name, c := range map[string]struct {
		offered []permissionOption
		want    []agent.ApprovalOption
	}{
		"grok": {
			[]permissionOption{
				{OptionID: "always-allow", Name: "Yes, and don't ask again for bash commands", Kind: "allow_always"},
				{OptionID: "allow-once", Name: "Yes, proceed", Kind: "allow_once"},
				{OptionID: "reject-once", Name: "No, and tell Grok what to do differently", Kind: "reject_once"},
				{OptionID: "reject-always", Name: "No, and don't ask again for this command", Kind: "reject_always"},
			},
			[]agent.ApprovalOption{
				{OptionID: "allow-once", Name: "Yes", Kind: "allow_once"},
				{OptionID: "always-allow", Name: "Yes, and don't ask again for bash commands", Kind: "allow_always"},
				{OptionID: "reject-once", Name: "No", Kind: "reject_once"},
				{OptionID: "reject-always", Name: "No, and don't ask again for this command", Kind: "reject_always"},
			},
		},
		"antigravity": {
			[]permissionOption{{OptionID: "allow", Name: "Allow", Kind: "allow_once"}, {OptionID: "deny", Name: "Deny", Kind: "reject_once"}},
			[]agent.ApprovalOption{{OptionID: "allow", Name: "Yes", Kind: "allow_once"}, {OptionID: "deny", Name: "No", Kind: "reject_once"}},
		},
		// Two answers of a kind need their own words to tell them apart.
		"two once": {
			[]permissionOption{{OptionID: "a", Name: "Run it here", Kind: "allow_once"}, {OptionID: "b", Name: "Run it in the sandbox", Kind: "allow_once"}},
			[]agent.ApprovalOption{{OptionID: "a", Name: "Run it here", Kind: "allow_once"}, {OptionID: "b", Name: "Run it in the sandbox", Kind: "allow_once"}},
		},
		// An agent may leave "once" unsaid.
		"unsaid": {
			[]permissionOption{{OptionID: "n", Name: "Reject", Kind: "reject"}, {OptionID: "y", Name: "Allow", Kind: "allow"}},
			[]agent.ApprovalOption{{OptionID: "y", Name: "Allow", Kind: "allow"}, {OptionID: "n", Name: "Reject", Kind: "reject"}},
		},
	} {
		if got := approvalOptions(c.offered); !slices.Equal(got, c.want) {
			t.Errorf("%s: %+v", name, got)
		}
	}
}
