package acp

import (
	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatwire"
	"github.com/repogoapp/host/internal/toollabel"
)

// ToolRow labels a call with the title the agent gave it ("Search Tesla
// news"), the one name every ACP agent sends; tools differ per agent, so
// only the kind is read from what the input names. An agent whose Config
// labels its own tools is labelled by them.
func (p *Provider) ToolRow(call agent.ToolCall) chatwire.Tool {
	// A result row doesn't repeat its call's input, so labelled again it
	// would lose what the call named ("Searched web" for a search); it keeps
	// the call row's label instead.
	if call.Name == "" || (len(call.Input) == 0 && (call.Output != "" || call.IsError)) {
		return chatwire.Tool{}
	}
	if p.cfg.Label != nil {
		if l, args, ok := p.cfg.Label(call.Name, call.Input); ok {
			return chatwire.Labeled(call.Name, l, args)
		}
	}
	args, _ := toollabel.Input(call.Input)
	return chatwire.Labeled(call.Name, label(call.Name, args), args)
}

// Resolve is the call as recorded: an ACP call is always one tool.
func (p *Provider) Resolve(call agent.ToolCall) agent.ToolCall { return call }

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
