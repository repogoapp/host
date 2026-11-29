package claude

import (
	"strconv"
	"strings"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatwire"
	"github.com/repogoapp/host/internal/toollabel"
)

// ToolRow is a Claude tool call on the chat lane (chatwire.Labeler): its
// label, a TodoWrite's list, a subagent's type, and whether a subagent or a
// workflow was launched to run in the background.
func (p *Provider) ToolRow(call agent.ToolCall) chatwire.Tool {
	background := strings.HasPrefix(call.Output, "Async agent launched") ||
		strings.HasPrefix(call.Output, "Workflow launched")
	if call.Name == "" {
		return chatwire.Tool{Background: background}
	}
	args, _ := toollabel.Input(call.Input)
	row := chatwire.Labeled(call.Name, label(call.Name, args), args)
	row.Background = background
	switch call.Name {
	case "TodoWrite":
		row.Todos = chatwire.Todos(call.Output, args)
	case "Task", "Agent":
		row.SubagentType = strings.TrimSpace(toollabel.String(args, "subagent_type"))
	}
	return row
}

// Resolve is the call as a sheet shows it: Claude's calls are what they say,
// but for a subagent's report, which loses the frame the CLI wraps it in for
// the model (see subagentReport).
func (p *Provider) Resolve(call agent.ToolCall) agent.ToolCall {
	if call.Name == "Task" || call.Name == "Agent" {
		call.Output, call.Result = subagentReport(call.Output, call.Result)
	}
	return call
}

// subagentReport splits a finished subagent's output into its report and the
// frame the CLI wraps it in for the model. Above the report: notes (the tools
// it used, a harness note) and a "[Subagent hand-back] … The report follows:"
// line, with the report under it indented two spaces. Below it: an
// "agentId: … (use SendMessage …)" line and a <usage> block of
// subagent_tokens, tool_uses and duration_ms. The usage moves into the result,
// copied so the stored call is left whole. Output without a frame, such as a
// background launch, is returned as is.
func subagentReport(output string, result *agent.ToolResult) (string, *agent.ToolResult) {
	body, usage := output, ""
	if report, ok := handedBack(body); ok {
		body = report
	}
	if start := strings.LastIndex(body, "<usage>"); start >= 0 && strings.HasSuffix(strings.TrimSpace(body), "</usage>") {
		usage = strings.TrimSuffix(strings.TrimSpace(body[start+len("<usage>"):]), "</usage>")
		body = body[:start]
	}
	trimmed := strings.TrimRight(body, " \t\n")
	if i := strings.LastIndex(trimmed, "\n"); i >= 0 || strings.HasPrefix(trimmed, "agentId: ") {
		line := trimmed[i+1:]
		if strings.HasPrefix(line, "agentId: ") && strings.Contains(line, "SendMessage") {
			body = trimmed[:max(i, 0)]
		}
	}
	if body == output {
		return output, result
	}
	out := agent.ToolResult{}
	if result != nil {
		out = *result
	}
	for _, line := range strings.Split(usage, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil {
			continue
		}
		switch strings.TrimSpace(key) {
		case "subagent_tokens", "total_tokens":
			out.Tokens = n
		case "tool_uses":
			out.ToolUses = int(n)
		case "duration_ms":
			out.DurationMS = n
		}
	}
	return strings.TrimLeft(strings.TrimRight(body, " \t\n"), "\n"), &out
}

// handBack opens the CLI's frame line. The CLI indents every line of the
// report, so only a line at column zero is the frame.
const handBack = "[Subagent hand-back]"

// handedBack is what follows the hand-back line, its indent removed, with the
// trailer still on its unindented last lines; ok is false without one.
func handedBack(output string) (string, bool) {
	var start int
	switch {
	case strings.HasPrefix(output, handBack):
	case strings.Contains(output, "\n"+handBack):
		start = strings.Index(output, "\n"+handBack) + 1
	default:
		return "", false
	}
	_, rest, ok := strings.Cut(output[start:], "\n")
	if !ok {
		return "", true
	}
	lines := strings.Split(rest, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimPrefix(line, "  ")
	}
	return strings.Join(lines, "\n"), true
}

func label(name string, args map[string]any) toollabel.Label {
	switch name {
	case "Read":
		return toollabel.Read(args)
	case "Edit", "MultiEdit", "Write":
		return toollabel.Edit(args)
	case "Bash":
		return toollabel.Shell(args)
	case "LS":
		return toollabel.List(args)
	case "Grep":
		return toollabel.Grep(args)
	case "Glob":
		return toollabel.Glob(args)
	case "WebSearch":
		return toollabel.WebSearch(toollabel.String(args, "query"))
	case "WebFetch":
		return toollabel.WebFetch(args)
	case "Task", "Agent":
		return toollabel.Subagent(args)
	case "Workflow":
		return toollabel.Workflow(args)
	case "TaskCreate":
		subject := toollabel.Preview(toollabel.String(args, "subject"), 48, "task")
		return toollabel.New(toollabel.KindTodo, "Creating task: "+subject, "Created task", "Task creation attempted")
	case "TaskUpdate":
		return taskUpdate(args)
	case "TodoWrite":
		return toollabel.Todos(args)
	case "AskUserQuestion":
		return toollabel.Question(args)
	case "ToolSearch":
		return toollabel.ToolSearch(args, func(name string) toollabel.Label { return label(name, nil) })
	case "EnterPlanMode":
		return toollabel.EnterPlanMode()
	case "ExitPlanMode":
		return toollabel.ExitPlanMode()
	case "Skill":
		skill := toollabel.Preview(toollabel.String(args, "skill"), 40, "skill")
		return toollabel.New(toollabel.KindSkill, "Loading skill: "+skill, "Loaded skill: "+skill, "Skill load attempted")
	case "Monitor":
		what := toollabel.Preview(toollabel.String(args, "description"), 40, "a background task")
		return toollabel.New(toollabel.KindWatch, "Watching "+what, "Watched "+what, "Watching failed")
	case "TaskOutput":
		return toollabel.New(toollabel.KindRead, "Reading background output", "Read background output", "Reading output failed")
	case "TaskStop":
		return toollabel.New(toollabel.KindStop, "Stopping a background task", "Stopped a background task", "Stopping failed")
	case "SendMessage":
		target := "another agent"
		if to := toollabel.String(args, "to"); to != "" {
			target = toollabel.Preview(to, 30, "")
		}
		return toollabel.New(toollabel.KindMessage, "Messaging "+target, "Messaged "+target, "Messaging failed")
	case "ListAgents":
		return toollabel.New(toollabel.KindAgents, "Listing agents", "Listed agents", "Listing agents failed")
	case "ScheduleWakeup":
		return toollabel.New(toollabel.KindSchedule, "Scheduling a wake-up", "Scheduled a wake-up", "Scheduling failed")
	case "LSP":
		return toollabel.New(toollabel.KindCode, "Asking the language server", "Asked the language server", "Language server failed")
	case "PushNotification":
		return toollabel.New(toollabel.KindNotify, "Sending a notification", "Sent a notification", "Notification failed")
	}
	return toollabel.Shared(name, args)
}

// taskUpdate reads as the task's subject when the update names one, else its id.
func taskUpdate(args map[string]any) toollabel.Label {
	id := toollabel.String(args, "taskId")
	if id == "" {
		id = "task"
	}
	task := "#" + id
	if subject, ok := args["subject"].(string); ok {
		task = toollabel.Preview(subject, 42, id)
	}
	return toollabel.New(toollabel.KindTodo, "Updating task "+task, "Updated task", "Task update attempted")
}
