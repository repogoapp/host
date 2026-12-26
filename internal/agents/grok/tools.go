package grok

import (
	"encoding/json"
	"strings"

	"github.com/repogoapp/host/internal/toollabel"
)

// questionTool is grok's tool that asks the user.
const questionTool = "ask_user_question"

// label names one of grok's tool calls the way RepoGo names Claude's and
// Codex's. grok's wire names change with the model's toolset (bash,
// run_terminal_cmd), but its input names the tool as a variant (ReadFile,
// Bash), so that is read first. Its argument names are read into the shared
// labels' words (path, command), which also gives a file row its file.
func label(tool string, input json.RawMessage) (toollabel.Label, map[string]any, bool) {
	raw, _ := toollabel.Input(input)
	args := map[string]any{}
	for k, v := range raw {
		args[k] = v
	}
	text := func(key string) string { return toollabel.String(raw, key) }
	if p := firstOf(text("target_file"), text("file_path"), text("path")); p != "" {
		args["path"] = p
	}
	if name, ok := mcpName(tool); ok {
		if inner, ok := raw["arguments"].(map[string]any); ok {
			args = inner
		}
		return toollabel.Shared(name, args), args, true
	}
	switch toolOf(tool, text("variant")) {
	case "read":
		return toollabel.Read(args), args, true
	case "edit":
		return toollabel.Edit(args), args, true
	case "shell":
		return toollabel.Shell(args), args, true
	case "grep":
		return toollabel.Grep(args), args, true
	case "list":
		args["path"] = firstOf(text("target_directory"), text("dir_path"), text("path"))
		return toollabel.List(args), args, true
	case "web_search":
		return toollabel.WebSearch(text("query")), args, true
	case "web_fetch":
		return toollabel.WebFetch(args), args, true
	case "todos":
		return toollabel.Todos(args), args, true
	case "task":
		return toollabel.Subagent(args), args, true
	case "question":
		return toollabel.Question(args), args, true
	case "enter_plan":
		return toollabel.EnterPlanMode(), args, true
	case "exit_plan":
		return toollabel.ExitPlanMode(), args, true
	case "task_output":
		return toollabel.New(toollabel.KindWatch, "Checking task", "Checked task", "Checking task attempted"), args, true
	case "kill_task":
		return toollabel.New(toollabel.KindStop, "Stopping task", "Stopped task", "Stopping task attempted"), args, true
	case "search_tools":
		q := toollabel.Preview(firstOf(text("query"), text("pattern")), 40, "tools")
		return toollabel.New(toollabel.KindSearch, "Searching "+q, "Searched "+q, "Tool search attempted"), args, true
	case "skill":
		return toollabel.New(toollabel.KindSkill, "Loading skill", "Loaded skill", "Loading skill attempted"), args, true
	}
	return toollabel.Shared(tool, args), args, true
}

// variants is the tool each of grok's input variants is.
var variants = map[string]string{
	"ReadFile": "read", "CodexReadFile": "read",
	"SearchReplace": "edit", "Write": "edit", "ApplyPatch": "edit", "HashlineEdit": "edit",
	"Bash": "shell", "Grep": "grep", "CodexGrepFiles": "grep", "ListDir": "list", "CodexListDir": "list",
	"WebSearch": "web_search", "WebFetch": "web_fetch", "TodoWrite": "todos", "Task": "task",
	"AskUserQuestion": "question", "EnterPlanMode": "enter_plan", "ExitPlanMode": "exit_plan",
	"TaskOutput": "task_output", "WaitTasks": "task_output", "KillTask": "kill_task",
	"SearchTool": "search_tools", "Skill": "skill",
}

// wireNames is the tool each of grok's wire names is, across its toolsets.
var wireNames = map[string]string{
	"read_file": "read", "read": "read",
	"search_replace": "edit", "write": "edit", "edit": "edit", "apply_patch": "edit", "hashline_edit": "edit",
	"bash": "shell", "run_terminal_cmd": "shell", "run_terminal_command": "shell", "shell": "shell",
	"grep": "grep", "grep_search": "grep", "list_dir": "list",
	"web_search": "web_search", "web_fetch": "web_fetch", "todo_write": "todos", "task": "task",
	questionTool: "question", "enter_plan_mode": "enter_plan", "exit_plan_mode": "exit_plan",
	"get_task_output": "task_output", "wait_tasks": "task_output", "kill_task": "kill_task",
	"search_tool": "search_tools", "skill": "skill",
}

// toolOf is the tool a call ran, by its input's variant, else its wire name.
func toolOf(name, variant string) string {
	if t, ok := variants[variant]; ok {
		return t
	}
	return wireNames[name]
}

// mcpName is an MCP tool's name as the shared labels read it,
// mcp__<server>__<tool>, from grok's <server>__<tool>.
func mcpName(tool string) (string, bool) {
	server, rest, ok := strings.Cut(tool, "__")
	if !ok || server == "" || rest == "" || server == "mcp" {
		return "", false
	}
	return "mcp__" + server + "__" + rest, true
}

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
