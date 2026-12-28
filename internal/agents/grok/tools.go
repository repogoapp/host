package grok

import (
	"encoding/json"
	"strings"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agents/acp"
	"github.com/repogoapp/host/internal/chatwire"
	"github.com/repogoapp/host/internal/toollabel"
)

// questionTool is grok's tool that asks the user.
const questionTool = "ask_user_question"

// tools is what each of grok's tools is called in a chat: Claude's or Codex's
// name for the same work, or grok's own where neither has it. grok's wire
// names change with the model's toolset (bash, run_terminal_cmd, Shell), so
// they are read as toolOf writes them: lowercase, without separators.
var tools = map[string]string{
	"read": "Read", "readfile": "Read", "viewimage": "view_image",
	"write": "Write", "edit": "Edit", "searchreplace": "Edit", "strreplace": "Edit",
	"editnotebook": "NotebookEdit", "applypatch": "apply_patch", "delete": "delete", "deletefile": "delete",
	"bash": "Bash", "shell": "Bash", "execute": "Bash", "runterminalcmd": "Bash", "runterminalcommand": "Bash",
	"grep": "Grep", "grepsearch": "Grep", "grepfiles": "Grep", "semanticsearch": "Grep", "glob": "Glob",
	"ls": "LS", "listdir": "LS", "lsp": "LSP",
	"websearch": "WebSearch", "webfetch": "WebFetch", "openpage": "WebFetch", "openpagewithfind": "WebFetch",
	"xsearch": "x_search", "xkeywordsearch": "x_search", "xsemanticsearch": "x_search",
	"xusersearch": "x_user_search", "xthreadfetch": "x_thread_fetch",
	"todowrite": "TodoWrite", "task": "Task", "spawnsubagent": "Task", "workflow": "Workflow",
	"askuserquestion": "AskUserQuestion", "askquestion": "AskUserQuestion",
	"enterplanmode": "EnterPlanMode", "exitplanmode": "ExitPlanMode",
	"taskoutput": "wait", "gettaskoutput": "wait", "getterminalcommandoutput": "wait",
	"getcommandorsubagentoutput": "wait", "awaitshell": "wait",
	"waittasks": "wait", "waitcommandsorsubagents": "wait",
	"killtask": "TaskStop", "killterminalcommand": "TaskStop", "killcommandorsubagent": "TaskStop",
	"sendsubagentmessage": "send_message", "monitor": "Monitor",
	"searchtool": "ToolSearch", "skill": "Skill", "updategoal": "update_goal",
	"memorysearch": "memory_search", "memoryget": "memory_get",
	"schedulercreate": "scheduler_create", "schedulerdelete": "scheduler_delete", "schedulerlist": "scheduler_list",
	"imagegen": "imagegen", "generateimage": "imagegen", "imageedit": "image_edit",
	"imagetovideo": "video_gen", "referencetovideo": "video_gen", "videogen": "video_gen",
	"sendfeedback": "send_feedback", "deployapp": "deploy_app", "initorupdateapp": "init_or_update_app",
	"requestsandboxaccess": "request_sandbox_access", "sandboxpermissions": "request_sandbox_access",
	"readlints": "read_lints", "createplan": "ExitPlanMode", "switchmode": "switch_mode",
	"listmcpresources": "list_mcp_resources", "fetchmcpresource": "read_mcp_resource",
}

// toolOf is the tool a call ran. grok's input names it as a variant (ReadFile,
// Bash) whatever the toolset, so that is read first; a variant or a name may
// carry the toolset it came from.
func toolOf(name, variant string) string {
	for _, n := range []string{variant, name} {
		n = strings.ToLower(strings.ReplaceAll(n, "_", ""))
		for _, set := range []string{"cursor", "codex", "hashline"} {
			n = strings.TrimPrefix(n, set)
		}
		if t, ok := tools[n]; ok {
			return t
		}
	}
	return name
}

// keys is the shared word for each argument grok names its own way.
var keys = map[string]string{
	"target_file": "file_path", "target_notebook": "file_path", "contents": "content",
	"target_directory": "path", "dir_path": "path", "glob_pattern": "pattern", "patch": "input",
}

// tool reads one of grok's calls (acp.Config.Tool).
func tool(call agent.ToolCall) (acp.Tool, bool) {
	raw, _ := toollabel.Input(call.Input)
	args := toollabel.Rename(raw, keys)
	variant := toollabel.String(raw, "variant")
	delete(args, "variant")
	// A search grok's servers ran is titled, not named, and says what it
	// looked for only in its result.
	if strings.HasPrefix(call.Name, webSearches) || strings.HasPrefix(call.Name, xSearches) {
		return searched(call)
	}
	text := func(key string) string { return toollabel.String(args, key) }
	if name, ok := mcpName(call.Name); ok && len(call.Input) > 0 {
		// Through use_tool, the tool's own arguments are one of its.
		if _, wrapped := raw["tool_name"]; wrapped {
			args, _ = raw["tool_input"].(map[string]any)
		} else {
			args = raw
		}
		return acp.Tool{Name: name, Label: toollabel.Shared(name, args), Args: args}, true
	}
	t := acp.Tool{Name: toolOf(call.Name, variant), Args: args}
	if t.Name == "TodoWrite" {
		return todos(t, call.Output)
	}
	if len(call.Input) == 0 {
		return acp.Tool{}, false
	}
	switch t.Name {
	case "Grep":
		if text("pattern") == "" {
			args["pattern"] = text("query")
		}
	case "Edit":
		// A call of several edits by line has no text for an edit's page to
		// compare; this name's page shows the result.
		if args["old_string"] == nil && args["new_string"] == nil {
			t.Name = "MultiEdit"
		}
	case "Workflow":
		if raw["validate_only"] == true {
			t.Name = "validate_workflow"
		}
		// What to run is an object naming its kind and holding it by that name.
		if source, ok := raw["source"].(map[string]any); ok {
			for _, k := range []string{"name", "script", "script_path"} {
				if v := toollabel.String(source, k); v != "" {
					args[k] = v
				}
			}
			delete(args, "source")
		}
	}
	return labeled(t), true
}

// counted is the name the apps count and open a tool by, for one labelled
// apart from it.
var counted = map[string]string{
	"image_edit": "imagegen",
	"x_search":   "WebSearch", "x_user_search": "WebSearch", "x_thread_fetch": "WebFetch",
}

func labeled(t acp.Tool) acp.Tool {
	t.Label = label(t.Name, t.Args)
	if name, ok := counted[t.Name]; ok {
		t.Name = name
	}
	return t
}

func label(name string, args map[string]any) toollabel.Label {
	text := func(key string) string { return toollabel.String(args, key) }
	switch name {
	case "Read":
		return toollabel.Read(args)
	case "Write", "Edit", "MultiEdit", "NotebookEdit", "apply_patch":
		return toollabel.Edit(args)
	case "view_image":
		file := toollabel.FileName(text("path"), "an image")
		return toollabel.New(toollabel.KindImage, "Viewing "+file, "Viewed "+file, "Viewing an image failed")
	case "Bash":
		return toollabel.Shell(args)
	case "Grep":
		return toollabel.Grep(args)
	case "Glob":
		return toollabel.Glob(args)
	case "LS":
		return toollabel.List(args)
	case "LSP":
		return toollabel.New(toollabel.KindCode, "Asking the language server", "Asked the language server", "Language server failed")
	case "WebSearch":
		return toollabel.WebSearch(text("query"))
	case "WebFetch":
		if pattern := text("pattern"); pattern != "" {
			p := toollabel.Preview(pattern, 40, "")
			return toollabel.New(toollabel.KindFetch, "Finding "+p+" in a page", "Found "+p+" in a page", "Finding in a page failed")
		}
		return toollabel.WebFetch(args)
	case "x_search":
		return searchX("X", text("query"))
	case "x_user_search":
		return searchX("X users", text("query"))
	case "x_thread_fetch":
		return toollabel.New(toollabel.KindWeb, "Reading an X post", "Read an X post", "Reading an X post failed")
	case "Task":
		return toollabel.Subagent(args)
	case "Workflow":
		return toollabel.Workflow(args)
	case "validate_workflow":
		what := toollabel.Preview(strings.TrimPrefix(toollabel.Workflow(args).Labels.Active, "Running "), 40, "")
		return toollabel.New(toollabel.KindAgents, "Checking "+what, "Checked "+what, "Checking a workflow failed")
	case "AskUserQuestion":
		return toollabel.Question(args)
	case "EnterPlanMode":
		return toollabel.EnterPlanMode()
	case "ExitPlanMode":
		return toollabel.ExitPlanMode()
	case "wait":
		return toollabel.TaskOutput()
	case "TaskStop":
		return toollabel.TaskStop()
	case "send_message":
		return toollabel.New(toollabel.KindMessage, "Messaging a subagent", "Messaged a subagent", "Messaging a subagent failed")
	case "Monitor":
		what := toollabel.Preview(text("description"), 40, "a background task")
		return toollabel.New(toollabel.KindWatch, "Watching "+what, "Watched "+what, "Watching failed")
	case "ToolSearch":
		return toollabel.ToolSearch(args)
	case "Skill":
		skill := toollabel.Preview(text("skill"), 40, "skill")
		return toollabel.New(toollabel.KindSkill, "Loading skill: "+skill, "Loaded skill: "+skill, "Skill load attempted")
	case "update_goal":
		if args["completed"] == true {
			return toollabel.New(toollabel.KindGoal, "Marking the goal done", "Marked the goal done", "Updating the goal failed")
		}
		return toollabel.New(toollabel.KindGoal, "Updating the goal", "Updated the goal", "Updating the goal failed")
	case "memory_search":
		what := ""
		if text("query") != "" {
			what = " for " + toollabel.Preview(text("query"), 40, "")
		}
		return toollabel.New(toollabel.KindSearch, "Searching memory"+what, "Searched memory"+what, "Memory search attempted")
	case "memory_get":
		return toollabel.New(toollabel.KindRead, "Reading memory", "Read memory", "Reading memory failed")
	case "scheduler_create":
		when := ""
		if text("interval") != "" {
			when = " every " + toollabel.Preview(text("interval"), 20, "")
		}
		return toollabel.New(toollabel.KindSchedule, "Scheduling a prompt"+when, "Scheduled a prompt"+when, "Scheduling failed")
	case "scheduler_delete":
		return toollabel.New(toollabel.KindSchedule, "Canceling a scheduled prompt", "Canceled a scheduled prompt", "Canceling a scheduled prompt failed")
	case "scheduler_list":
		return toollabel.New(toollabel.KindSchedule, "Listing scheduled prompts", "Listed scheduled prompts", "Listing scheduled prompts failed")
	case "imagegen":
		return toollabel.Generate("an image")
	case "image_edit":
		return toollabel.New(toollabel.KindImage, "Editing an image", "Edited an image", "Editing an image failed")
	case "video_gen":
		return toollabel.Generate("a video")
	case "send_feedback":
		return toollabel.New(toollabel.KindMessage, "Sending feedback to xAI", "Sent feedback to xAI", "Sending feedback failed")
	case "deploy_app":
		return toollabel.New(toollabel.KindTool, "Deploying the app", "Deployed the app", "Deploying the app failed")
	case "init_or_update_app":
		return toollabel.New(toollabel.KindTool, "Setting up the app", "Set up the app", "Setting up the app failed")
	case "request_sandbox_access":
		return toollabel.New(toollabel.KindQuestion, "Asking for permission", "Asked for permission", "Permission request failed")
	case "read_lints":
		return toollabel.New(toollabel.KindCode, "Checking for lint errors", "Checked for lint errors", "Checking for lint errors failed")
	case "list_mcp_resources":
		return toollabel.New(toollabel.KindMCP, "Listing MCP resources", "Listed MCP resources", "Listing MCP resources failed")
	case "read_mcp_resource":
		return toollabel.New(toollabel.KindMCP, "Reading an MCP resource", "Read an MCP resource", "Reading an MCP resource failed")
	}
	return toollabel.Shared(name, args)
}

// searchX is a search of X, or of its users, for query.
func searchX(where, query string) toollabel.Label {
	if query != "" {
		where += " for " + toollabel.Preview(query, 40, "")
	}
	return toollabel.New(toollabel.KindWeb, "Searching "+where, "Searched "+where, "X search attempted")
}

// todos is a todo_write. One that merges sends only the items it changes, so
// the list is the one its result has, and until then there is none.
func todos(t acp.Tool, output string) (acp.Tool, bool) {
	var result struct {
		TodosUpdated struct {
			Todos []any `json:"todos"`
		}
	}
	if json.Unmarshal([]byte(output), &result) == nil && len(result.TodosUpdated.Todos) > 0 {
		t.Args["todos"] = result.TodosUpdated.Todos
	} else if len(t.Args) == 0 {
		return acp.Tool{}, false
	}
	t.Label = toollabel.Todos(t.Args)
	if output == "" && t.Args["merge"] == true {
		delete(t.Args, "todos")
	}
	return t, true
}

// The titles grok gives the searches its servers run.
const (
	webSearches = "Web search:"
	xSearches   = "X search:"
)

// searched is a search grok's servers ran: until its result, only where it
// looked; then what the result says it did, a search, a page opened or a
// look through one.
func searched(call agent.ToolCall) (acp.Tool, bool) {
	var result struct {
		// Web: what it did.
		Action map[string]any `json:"action"`
		// X: the tool and its arguments, which are JSON in a string.
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
	}
	_ = json.Unmarshal([]byte(call.Output), &result)
	if strings.HasPrefix(call.Name, xSearches) {
		t := acp.Tool{Name: "x_search", Args: map[string]any{}}
		if args, _ := toollabel.Input(result.Input); args != nil {
			t.Name, t.Args = toolOf(result.Name, ""), args
			if post := toollabel.String(args, "post_id"); post != "" {
				args["url"] = "https://x.com/i/status/" + post
			}
		} else if len(call.Input) == 0 {
			return acp.Tool{}, false
		}
		return labeled(t), true
	}
	args := map[string]any{}
	for _, k := range []string{"query", "url", "pattern"} {
		if v := toollabel.String(result.Action, k); v != "" {
			args[k] = v
		}
	}
	if len(args) == 0 {
		if len(call.Input) == 0 {
			return acp.Tool{}, false
		}
		return acp.Tool{Name: "WebSearch", Args: args,
			Label: toollabel.New(toollabel.KindWeb, "Searching the web", "Searched the web", "Web search attempted")}, true
	}
	t := acp.Tool{Name: "WebSearch", Args: args}
	if args["url"] != nil {
		t.Name = "WebFetch"
	}
	return labeled(t), true
}

// resolve is a call as its page shows it: a subagent's report without the
// lines grok adds for the model, and what grok's servers looked up as the
// links it found or the page it read, since its result holds nothing else.
func resolve(run chatwire.Labeler, call agent.ToolCall) agent.ToolCall {
	title := call.Name
	call = run.Resolve(call)
	switch {
	case call.Name == "Task":
		call.Output, _, _ = strings.Cut(call.Output, "\n\n<subagent_meta>")
	case !call.IsError && (strings.HasPrefix(title, webSearches) || strings.HasPrefix(title, xSearches)):
		var result struct {
			Action struct {
				Sources []agent.ToolURL `json:"sources"`
			} `json:"action"`
		}
		if json.Unmarshal([]byte(call.Output), &result) != nil {
			break
		}
		call.Output = ""
		if call.Name == "WebFetch" {
			args, _ := toollabel.Input(call.Input)
			call.Output = toollabel.String(args, "url")
		}
		if len(result.Action.Sources) > 0 {
			call.Result = &agent.ToolResult{URLs: result.Action.Sources}
		}
	}
	return call
}

// mcpText is an MCP tool's own answer, out of the object grok reports it in;
// any other result is as sent.
func mcpText(out string) string {
	var result struct {
		Type   string `json:"type"`
		Output struct {
			Okay string `json:"OkayOutput"`
		} `json:"output"`
	}
	if json.Unmarshal([]byte(out), &result) != nil || result.Type != "MCP" || result.Output.Okay == "" {
		return out
	}
	return result.Output.Okay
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
