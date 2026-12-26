package antigravity

import (
	"encoding/json"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/toollabel"
)

func TestAgysToolsReadLikeClaudesAndCodexs(t *testing.T) {
	cases := []struct {
		tool, input, name string
		kind              toollabel.Kind
		active, completed string
	}{
		{"read_file", `{"Path":"/w/src/README.md","StartLine":1}`, "Read", toollabel.KindRead, "Reading README.md", "Read README.md"},
		{"write_file", `{"Path":"/w/hi.txt","Content":"hi"}`, "Write", toollabel.KindEdit, "Editing hi.txt", "Edited hi.txt"},
		{"edit_file", `{"Path":"/w/main.go","Target":"a","Replacement":"b"}`, "Edit", toollabel.KindEdit, "Editing main.go", "Edited main.go"},
		{"run_command", `{"CommandLine":"ls -1","toolSummary":"List directory contents"}`, "Bash", toollabel.KindShell, "List directory contents", "List directory contents"},
		{"run_command", `{"CommandLine":"go test ./..."}`, "Bash", toollabel.KindShell, "go test ./...", "go test ./..."},
		{"search_web", `{"query":"t3code github"}`, "WebSearch", toollabel.KindWeb, "Searching t3code github", "Searched t3code github"},
		{"ask_question", `{"questions":[{"question":"Which colour?","options":["Red"]}]}`, "AskUserQuestion", toollabel.KindQuestion, "Which colour?", "Answered question"},
		{"invoke_subagent", `{"Role":"Code reviewer","Prompt":"Review the diff"}`, "Task", toollabel.KindAgent, "Running Code reviewer", "Ran Code reviewer"},
		{"manage_task", `{"Action":"status","TaskId":"t1"}`, "wait", toollabel.KindRead, "Reading background output", "Read background output"},
		{"manage_task", `{"Action":"kill","TaskId":"t1"}`, "TaskStop", toollabel.KindStop, "Stopping a background task", "Stopped a background task"},
		{"mcp_repogo_6f15d105_chats_update", `{"chat_id":"c","title":"t"}`, "mcp__repogo__chats_update", toollabel.KindMCP, "Chats update · repogo", "Chats update · repogo"},
		{"mcp_repogo_plugin_call", `{"method":"m"}`, "mcp__repogo__plugin_call", toollabel.KindMCP, "Plugin call · repogo", "Plugin call · repogo"},
		{"mcp_probe_ping", `{}`, "mcp__probe__ping", toollabel.KindMCP, "Ping · probe", "Ping · probe"},
		{"call_mcp_tool", `{"ServerName":"repogo_7f24da2f","ToolName":"browser","Arguments":{"action":"tap"}}`, "mcp__repogo__browser", toollabel.KindMCP, "Browser · repogo", "Browser · repogo"},
		{"mcp_repogo_screens_tap", `{"ref":"e1","toolSummary":"Tap Open Chats button"}`, "mcp__repogo__screens_tap", toollabel.KindMCP, "Tap Open Chats button", "Tap Open Chats button"},
		{"update_steps", `{"steps":[{"title":"Build","status":"done"},{"title":"Test","status":"in_progress"}]}`, "TodoWrite", toollabel.KindTodo, "Updating 2 todos", "Updated 2 todos"},
		{"schedule", `{"DurationSeconds":120,"Prompt":"Try again"}`, "ScheduleWakeup", toollabel.KindSchedule, "Scheduling a wake-up in 2m", "Scheduled a wake-up in 2m"},
		{"schedule", `{"CronExpression":"0 9 * * *","Prompt":"Look"}`, "ScheduleWakeup", toollabel.KindSchedule, "Scheduling a repeating prompt", "Scheduled a repeating prompt"},
		{"send_message", `{"Recipient":"849331fd-6ed2-4867-9d13-b9318096f523","Message":"hi"}`, "send_message", toollabel.KindMessage, "Messaging a subagent", "Messaged a subagent"},
		{"define_subagent", `{"Name":"reviewer"}`, "define_subagent", toollabel.KindAgents, "Setting up the reviewer subagent", "Set up the reviewer subagent"},
		{"manage_subagents", `{"Action":"list"}`, "list_agents", toollabel.KindAgents, "Listing subagents", "Listed subagents"},
		{"manage_subagents", `{"Action":"kill","ConversationIds":["a"]}`, "close_agent", toollabel.KindStop, "Stopping a subagent", "Stopped a subagent"},
		{"manage_subagents", `{"Action":"kill_all"}`, "close_agent", toollabel.KindStop, "Stopping all subagents", "Stopped all subagents"},
		{"run_workflow", `{"Description":"Check the docs","Script":"x"}`, "Workflow", toollabel.KindAgents, "Running Check the docs", "Ran Check the docs"},
		{"generate_image", `{"Prompt":"A bridge","ImageName":"bridge"}`, "imagegen", toollabel.KindImage, "Generating an image", "Generated an image"},
		{"list_resources", `{"ServerName":"repogo"}`, "list_mcp_resources", toollabel.KindMCP, "Listing MCP resources", "Listed MCP resources"},
		{"grep_search", `{"Query":"TODO","SearchPath":"/w"}`, "Grep", toollabel.KindSearch, "Searching TODO", "Searched TODO"},
	}
	for _, c := range cases {
		got, ok := tool(agent.ToolCall{Name: c.tool, Input: json.RawMessage(c.input)})
		l := got.Label
		if !ok || got.Name != c.name || l.Kind != c.kind || l.Labels.Active != c.active || l.Labels.Completed != c.completed {
			t.Errorf("%s %s: %s %+v", c.tool, c.input, got.Name, l)
		}
	}
}

// Calls RepoGo recorded under agy's titles, before they were kept by tool
// name, are told apart by their arguments.
func TestCallsRecordedByTitleAreToldByTheirArguments(t *testing.T) {
	cases := []struct{ title, input, completed string }{
		{"File .internal/.plans/LAYOUT.md", `{"Path":"/w/.plans/LAYOUT.md"}`, "Read LAYOUT.md"},
		{"File hi.txt", `{"Path":"/w/hi.txt","Content":"hi"}`, "Edited hi.txt"},
		{"File main.go", `{"Path":"/w/main.go","Target":"a","Replacement":"b"}`, "Edited main.go"},
		{"rg -n \"x\" apps", `{"CommandLine":"rg -n \"x\" apps","toolSummary":"Search the apps"}`, "Search the apps"},
		{"Run mcp_probe_ping", `{"toolSummary":"Ping probe server"}`, "Ping probe server"},
		{`"rank 2" elliptic curve on Web`, `{"query":"rank 2 elliptic curve"}`, "Searched rank 2 elliptic curve"},
		{"Run mcp_docs_search", `{"query":"x"}`, "Search · docs"},
		{"Run manage_task", `{"toolSummary":"Check on the build"}`, "Read background output"},
	}
	for _, c := range cases {
		got, _ := tool(agent.ToolCall{Name: c.title, Input: json.RawMessage(c.input)})
		if l := got.Label; l.Labels.Completed != c.completed {
			t.Errorf("%s: %q", c.title, got.Label.Labels.Completed)
		}
	}
}

// A file row names its file, from agy's capitalised Path.
func TestAgysFileCallsNameTheirFile(t *testing.T) {
	p := New(agent.Dependencies{Root: t.TempDir()})
	defer p.Close()
	row := p.ToolRow(agent.ToolCall{CallID: "c", Name: "edit_file", Input: json.RawMessage(`{"Path":"/w/app/main.go"}`)})
	if row.Labels == nil || row.Labels.Completed != "Edited main.go" || row.File == "" {
		t.Fatalf("row %+v", row)
	}
}

// A call's page reads its arguments by Claude's names for them.
func TestAgysPagesReadTheSharedArguments(t *testing.T) {
	p := New(agent.Dependencies{Root: t.TempDir()})
	defer p.Close()
	for _, c := range []struct{ tool, input, want string }{
		{"run_command", `{"CommandLine":"ls","toolSummary":"List files"}`, `{"command":"ls","description":"List files"}`},
		{"read_file", `{"Path":"/w/a.go","StartLine":10,"EndLine":19}`, `{"file_path":"/w/a.go","limit":10,"offset":10}`},
		{"read_file", `{"Path":"/w/a.go","EndLine":20}`, `{"file_path":"/w/a.go","limit":20,"offset":1}`},
		{"edit_file", `{"Path":"/w/a.go","Edits":[{"Target":"a","Replacement":"b"},{"Target":"c","Replacement":"d"}]}`,
			`{"file_path":"/w/a.go","new_string":"b\n⋯\nd","old_string":"a\n⋯\nc"}`},
		{"call_mcp_tool", `{"ServerName":"docs","ToolName":"find","Arguments":{"Path":"x"}}`, `{"Path":"x"}`},
		{"call_mcp_tool", `{"ServerName":"docs","ToolName":"all"}`, `{}`},
	} {
		if got := p.Resolve(agent.ToolCall{Name: c.tool, Input: json.RawMessage(c.input)}); string(got.Input) != c.want {
			t.Errorf("%s: %s", c.tool, got.Input)
		}
	}
	// A result row leaves its call's row as it was.
	if row := p.ToolRow(agent.ToolCall{Name: "mcp_repogo_screens_tap"}); row.Name != "" || row.Labels != nil {
		t.Errorf("result row %+v", row)
	}
}
