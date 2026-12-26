package antigravity

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agents/acp"
	"github.com/repogoapp/host/internal/toollabel"
)

// tools is what each of agy's tools is called in a chat: Claude's or Codex's
// name for the same work, or agy's own where neither has it. Its earlier
// releases' names (view_file, write_to_file) are in their saved chats.
var tools = map[string]string{
	"read_file": "Read", "view_file": "Read", "view_file_outline": "Read", "view_code_item": "Read",
	"write_file": "Write", "write_to_file": "Write",
	"edit_file": "Edit", "replace_file_content": "Edit", "multi_replace_file_content": "Edit",
	"run_command": "Bash", "send_command_input": "write_stdin", "command_status": "wait",
	"grep_search": "Grep", "find_by_name": "Glob", "list_dir": "LS",
	"search_web": "WebSearch", "read_url_content": "WebFetch",
	"update_steps": "TodoWrite", "update_focus": "update_focus", "ask_question": "AskUserQuestion",
	"ask_permission": "ask_permission", "ask_custom_permission": "ask_permission",
	"invoke_subagent": "Task", "define_subagent": "define_subagent", "manage_subagents": "manage_subagents",
	"send_message": "send_message", "swarm": "swarm", "run_workflow": "Workflow",
	"manage_task": "manage_task", "schedule": "ScheduleWakeup",
	"call_mcp_tool": "call_mcp_tool", "list_resources": "list_mcp_resources", "read_resource": "read_mcp_resource",
	"generate_image": "imagegen", "generate_video": "video_gen", "generate_audio": "audio_gen",
}

// keys is the shared word for each argument agy names its own way.
var keys = map[string]string{
	"Path": "file_path", "AbsolutePath": "file_path", "TargetFile": "file_path",
	"DirectoryPath": "path", "SearchPath": "path", "SearchDirectory": "path",
	"Content": "content", "CodeContent": "content",
	"Target": "old_string", "TargetContent": "old_string",
	"Replacement": "new_string", "ReplacementContent": "new_string",
	"CommandLine": "command", "Query": "query", "Pattern": "pattern", "Url": "url",
	"Role": "description", "Prompt": "prompt", "TypeName": "subagent_type",
	"Script": "script", "steps": "todos",
}

// tool reads one of agy's calls (acp.Config.Tool). Its result adds nothing to
// what the call's input names.
func tool(call agent.ToolCall) (acp.Tool, bool) {
	raw, _ := toollabel.Input(call.Input)
	if len(call.Input) == 0 {
		return acp.Tool{}, false
	}
	// agy titles a tool it has no words for "Run <tool>".
	name, summary := strings.TrimPrefix(call.Name, "Run "), toollabel.String(raw, "toolSummary")
	if mcp, ok := mcpName(name); ok {
		delete(raw, "toolSummary")
		return mcpTool(mcp, raw, summary), true
	}
	args := toollabel.Rename(raw, keys)
	delete(args, "toolSummary")
	text := func(key string) string { return toollabel.String(args, key) }
	t := acp.Tool{Name: toolOf(name, raw), Args: args}
	switch t.Name {
	case "call_mcp_tool":
		if server, name := text("ServerName"), text("ToolName"); server != "" && name != "" {
			if m := repogoServer.FindStringSubmatch(server + "_" + name); m != nil {
				server, name = agent.ToolsServer, m[2]
			}
			inner, _ := raw["Arguments"].(map[string]any)
			return mcpTool("mcp__"+server+"__"+name, inner, summary), true
		}
	case "Read":
		start, end := toollabel.Int(raw, "StartLine"), toollabel.Int(raw, "EndLine")
		if start > 0 || end > 0 {
			start = max(start, 1)
			args["offset"] = start
			if end >= start {
				args["limit"] = end - start + 1
			}
			delete(args, "StartLine")
			delete(args, "EndLine")
		}
	case "Edit":
		joinEdits(args)
	case "Bash":
		// agy's own summary of the command, as Claude's Bash description is.
		if summary != "" {
			args["description"] = summary
		}
	case "Grep":
		args["pattern"] = text("query")
		delete(args, "query")
	case "TodoWrite":
		for _, step := range toollabel.Dicts(args, "todos") {
			if step["status"] == "done" {
				step["status"] = "completed"
			}
		}
	case "Workflow":
		args["name"] = text("Description")
	case "manage_task":
		switch strings.ToLower(text("Action")) {
		case "kill", "stop", "cancel", "terminate":
			t.Name = "TaskStop"
		case "input", "send_input", "write":
			t.Name = "write_stdin"
		case "list":
			t.Name = "list_tasks"
		default:
			t.Name = "wait"
		}
	case "manage_subagents":
		switch strings.ToLower(text("Action")) {
		case "kill", "kill_all":
			t.Name = "close_agent"
		default:
			t.Name = "list_agents"
		}
	}
	t.Label = label(t.Name, args)
	return t, true
}

// joinEdits is a call's several edits as the one its page draws, a line of
// dots, the same on both sides, between the places it changes.
func joinEdits(args map[string]any) {
	for _, key := range []string{"Edits", "ReplacementChunks"} {
		var from, to []string
		for _, edit := range toollabel.Dicts(args, key) {
			from = append(from, toollabel.String(edit, "Target")+toollabel.String(edit, "TargetContent"))
			to = append(to, toollabel.String(edit, "Replacement")+toollabel.String(edit, "ReplacementContent"))
		}
		if len(from) > 0 {
			args["old_string"], args["new_string"] = strings.Join(from, "\n⋯\n"), strings.Join(to, "\n⋯\n")
			delete(args, key)
		}
	}
}

// mcpTool is an MCP server's tool, read as agy says what the call is for
// ("Tap the Browser tab") when it does.
func mcpTool(name string, args map[string]any, summary string) acp.Tool {
	l := toollabel.Shared(name, args)
	if summary != "" {
		line := toollabel.Preview(summary, 40, "")
		l.Labels.Active, l.Labels.Completed = line, line
	}
	return acp.Tool{Name: name, Label: l, Args: args}
}

// label names a tool in the words Claude's and Codex's labels use.
func label(name string, args map[string]any) toollabel.Label {
	text := func(key string) string { return toollabel.String(args, key) }
	switch name {
	case "Read":
		return toollabel.Read(args)
	case "Write", "Edit":
		return toollabel.Edit(args)
	case "Bash":
		return toollabel.Shell(args)
	case "write_stdin":
		return toollabel.New(toollabel.KindShell, "Sending input to a command", "Sent input to a command", "Sending input failed")
	case "wait":
		return toollabel.TaskOutput()
	case "TaskStop":
		return toollabel.TaskStop()
	case "list_tasks":
		return toollabel.New(toollabel.KindWatch, "Listing background tasks", "Listed background tasks", "Listing background tasks failed")
	case "Grep":
		return toollabel.Grep(args)
	case "Glob":
		return toollabel.Glob(args)
	case "LS":
		return toollabel.List(args)
	case "WebSearch":
		return toollabel.WebSearch(text("query"))
	case "WebFetch":
		return toollabel.WebFetch(args)
	case "TodoWrite":
		return toollabel.Todos(args)
	case "update_focus":
		focus := toollabel.Preview(text("focus"), 40, "the task")
		return toollabel.New(toollabel.KindGoal, "Focusing on "+focus, "Focused on "+focus, "Changing focus failed")
	case "AskUserQuestion":
		return toollabel.Question(args)
	case "ask_permission":
		return toollabel.New(toollabel.KindQuestion, "Asking for permission", "Asked for permission", "Permission request failed")
	case "Task":
		return toollabel.Subagent(args)
	case "define_subagent":
		who := toollabel.Preview(text("Name"), 30, "new")
		return toollabel.New(toollabel.KindAgents, "Setting up the "+who+" subagent", "Set up the "+who+" subagent", "Setting up a subagent failed")
	case "list_agents":
		return toollabel.New(toollabel.KindAgents, "Listing subagents", "Listed subagents", "Listing subagents failed")
	case "close_agent":
		who := "a subagent"
		if ids, _ := args["ConversationIds"].([]any); len(ids) > 1 {
			who = fmt.Sprintf("%d subagents", len(ids))
		} else if strings.EqualFold(text("Action"), "kill_all") {
			who = "all subagents"
		}
		return toollabel.New(toollabel.KindStop, "Stopping "+who, "Stopped "+who, "Stopping "+who+" failed")
	case "swarm":
		return toollabel.New(toollabel.KindAgents, "Managing subagents", "Managed subagents", "Managing subagents failed")
	case "send_message":
		// agy addresses a subagent by its conversation's id.
		who := "a subagent"
		if text("Recipient") == "@children" {
			who = "all subagents"
		}
		return toollabel.New(toollabel.KindMessage, "Messaging "+who, "Messaged "+who, "Messaging "+who+" failed")
	case "Workflow":
		return toollabel.Workflow(args)
	case "ScheduleWakeup":
		what := "a wake-up"
		if text("CronExpression") != "" {
			what = "a repeating prompt"
		} else if s := toollabel.Int(args, "DurationSeconds"); s > 0 {
			what += " in " + span(s)
		}
		return toollabel.New(toollabel.KindSchedule, "Scheduling "+what, "Scheduled "+what, "Scheduling failed")
	case "list_mcp_resources":
		return toollabel.New(toollabel.KindMCP, "Listing MCP resources", "Listed MCP resources", "Listing MCP resources failed")
	case "read_mcp_resource":
		return toollabel.New(toollabel.KindMCP, "Reading an MCP resource", "Read an MCP resource", "Reading an MCP resource failed")
	case "imagegen":
		return toollabel.Generate("an image")
	case "video_gen":
		return toollabel.Generate("a video")
	case "audio_gen":
		return toollabel.Generate("audio")
	}
	return toollabel.Shared(name, args)
}

// span is a wait in its largest whole unit: 45s, 2m, 1h.
func span(seconds int) string {
	switch {
	case seconds%3600 == 0:
		return fmt.Sprintf("%dh", seconds/3600)
	case seconds%60 == 0:
		return fmt.Sprintf("%dm", seconds/60)
	}
	return fmt.Sprintf("%ds", seconds)
}

// toolOf is the tool a call ran. A saved call may carry agy's title ("File
// main.go", "ls -1") instead of a tool's name, so for a name agy doesn't use,
// the tool is told by its arguments.
func toolOf(name string, args map[string]any) string {
	if t, ok := tools[name]; ok {
		return t
	}
	has := func(key string) bool { _, ok := args[key]; return ok }
	switch {
	case has("CommandLine"):
		return "Bash"
	case has("Path") && has("Content"):
		return "Write"
	case has("Path") && (has("Target") || has("Replacement") || has("Edits")):
		return "Edit"
	case has("Path"):
		return "Read"
	case has("questions"):
		return "AskUserQuestion"
	case has("Prompt") && has("Role"):
		return "Task"
	case has("Action") && has("TaskId"):
		return "manage_task"
	case has("query"):
		return "WebSearch"
	}
	return name
}

// repogoServer is RepoGo's MCP server as agy names its tools: repogo, or
// repogo with the id a terminal's config gives it (repogo_6f15d105).
var repogoServer = regexp.MustCompile(`^` + agent.ToolsServer + `(_[0-9a-f]{8})?_(.+)$`)

// mcpName is an MCP tool's name as the shared labels read it,
// mcp__<server>__<tool>, from agy's mcp_<server>_<tool>. A server name may
// hold underscores too, so RepoGo's own is matched whole and any other is
// taken to end at the first underscore.
func mcpName(tool string) (string, bool) {
	rest, ok := strings.CutPrefix(tool, "mcp_")
	if !ok || rest == "" {
		return "", false
	}
	if m := repogoServer.FindStringSubmatch(rest); m != nil {
		return "mcp__" + agent.ToolsServer + "__" + m[2], true
	}
	server, name, ok := strings.Cut(rest, "_")
	if !ok || name == "" {
		return "mcp__" + agent.ToolsServer + "__" + rest, true
	}
	return "mcp__" + server + "__" + name, true
}
