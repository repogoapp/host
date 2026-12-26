package acp

import (
	"encoding/json"
	"strings"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatwire"
	"github.com/repogoapp/host/internal/toollabel"
)

// Tool is an agent's call in the words the apps know: they count a run of
// calls and pick a call's page by its tool's name, and read the page from its
// arguments, both as Claude and Codex write them (Bash's command, Read's
// file_path).
type Tool struct {
	Name  string
	Label toollabel.Label
	Args  map[string]any
}

// input is the call's arguments as JSON.
func (t Tool) input() json.RawMessage {
	if t.Args == nil {
		return json.RawMessage(`{}`)
	}
	raw, _ := json.Marshal(t.Args)
	return raw
}

// asked is an approval's title, all a phone shows of it. A command's or an MCP
// call's line may be the agent's own description, which could say anything, so
// those are the command and the tool instead.
func (t Tool) asked() string {
	switch {
	case t.Name == "Bash":
		return toollabel.Preview(toollabel.ShellCommand(t.Args), 200, "Run a command")
	case strings.HasPrefix(t.Name, "mcp__"):
		return toollabel.Shared(t.Name, t.Args).Labels.Active
	}
	return t.Label.Labels.Active
}

// askedInput is an approval's input: all the agent sent, with the arguments
// the apps and pushes look for under the names they look for.
func (t Tool) askedInput(sent json.RawMessage) json.RawMessage {
	// Kept as sent: a long id read as a number would lose its last digits.
	var args map[string]json.RawMessage
	if json.Unmarshal(sent, &args) != nil || args == nil {
		return sent
	}
	for _, key := range []string{"command", "file_path", "path", "url", "pattern"} {
		if v := toollabel.String(t.Args, key); v != "" {
			args[key], _ = json.Marshal(v)
		}
	}
	raw, _ := json.Marshal(args)
	return raw
}

// ToolRow labels a call as its agent's Config reads it, else with the title
// the agent gave it ("Search Tesla news"), whose kind is read from what the
// input names.
func (p *Provider) ToolRow(call agent.ToolCall) chatwire.Tool {
	if call.Name == "" {
		return chatwire.Tool{}
	}
	if p.cfg.Tool != nil {
		t, ok := p.cfg.Tool(call)
		if !ok {
			return chatwire.Tool{}
		}
		row := chatwire.Labeled(t.Name, t.Label, t.Args)
		switch t.Name {
		case "TodoWrite":
			row.Todos = chatwire.Todos("", t.Args)
		case "Task":
			row.SubagentType = strings.TrimSpace(toollabel.String(t.Args, "subagent_type"))
		}
		return row
	}
	// A result row doesn't repeat its call's input, so labelled again it
	// would lose the call's kind; it keeps the call row's label instead.
	if len(call.Input) == 0 && (call.Output != "" || call.IsError) {
		return chatwire.Tool{}
	}
	args, _ := toollabel.Input(call.Input)
	return chatwire.Labeled(call.Name, label(call.Name, args), args)
}

// Resolve is the call as its page shows it: named and with its input as the
// agent's Config reads them.
func (p *Provider) Resolve(call agent.ToolCall) agent.ToolCall {
	if p.cfg.Tool != nil {
		if t, ok := p.cfg.Tool(call); ok {
			call.Name, call.Input = t.Name, t.input()
		}
	}
	return call
}

func label(title string, args map[string]any) toollabel.Label {
	line := toollabel.Preview(title, 40, "tool")
	return toollabel.New(kind(args), line, line, line+" failed")
}

// kind is the work a call's input names.
func kind(args map[string]any) toollabel.Kind {
	switch {
	case toollabel.ShellCommand(args) != "":
		return toollabel.KindShell
	case toollabel.String(args, "query") != "":
		return toollabel.KindSearch
	case toollabel.String(args, "url") != "":
		return toollabel.KindWeb
	case toollabel.String(args, "path") != "" || toollabel.String(args, "file_path") != "":
		return toollabel.KindRead
	}
	return toollabel.KindTool
}
