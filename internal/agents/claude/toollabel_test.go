package claude

import (
	"encoding/json"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/toollabel"
)

func toolLabel(name, input string) toollabel.Label {
	args, _ := toollabel.Input(json.RawMessage(input))
	return label(name, args)
}

// Claude's tools by the names its transcripts use; anything else falls to the
// shared vocabulary.
func TestToolLabel(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		want        toollabel.Label
	}{
		{"Read", `{"file_path":"/repo/apps/host/go.mod"}`,
			toollabel.New(toollabel.KindRead, "Reading go.mod", "Read go.mod", "Reading files attempted")},
		{"Edit", `{"file_path":"/repo/Chat.swift"}`,
			toollabel.New(toollabel.KindEdit, "Editing Chat.swift", "Edited Chat.swift", "Editing file attempted")},
		{"MultiEdit", `{"file_path":"/repo/a.go"}`,
			toollabel.New(toollabel.KindEdit, "Editing a.go", "Edited a.go", "Editing file attempted")},
		{"Write", `{"file_path":"/repo/new.md"}`,
			toollabel.New(toollabel.KindEdit, "Editing new.md", "Edited new.md", "Editing file attempted")},
		{"Bash", `{"command":"go test ./...","description":"Run the host tests"}`,
			toollabel.New(toollabel.KindShell, "Run the host tests", "Run the host tests", "Command attempted")},
		{"Bash", `{"command":"git status"}`,
			toollabel.New(toollabel.KindShell, "git status", "git status", "Command attempted")},
		{"Grep", `{"pattern":"TODO"}`,
			toollabel.New(toollabel.KindSearch, "Searching TODO", "Searched TODO", "Grep search attempted")},
		{"Glob", `{"pattern":"*.swift"}`,
			toollabel.New(toollabel.KindSearch, "Searching *.swift", "Searched *.swift", "Glob search attempted")},
		{"LS", `{"path":"/a/b/c"}`,
			toollabel.New(toollabel.KindRead, "Listing .../b/c", "Listed .../b/c", "Listing directory attempted")},
		{"WebSearch", `{"query":"flatbuffers swift"}`,
			toollabel.New(toollabel.KindWeb, "Searching flatbuffers swift", "Searched flatbuffers swift", "Web search attempted")},
		{"WebFetch", `{"url":"https://go.dev/doc"}`,
			toollabel.New(toollabel.KindFetch, "Fetching https://go.dev/doc", "Fetched https://go.dev/doc", "Fetch attempted")},
		{"Agent", `{"description":"Explore the relay","subagent_type":"Explore"}`,
			toollabel.New(toollabel.KindAgent, "Running Explore the relay", "Ran Explore the relay", "Subagent failed: Explore the relay")},
		{"Task", `{"prompt":"Find the bug"}`,
			toollabel.New(toollabel.KindAgent, "Running Find the bug", "Ran Find the bug", "Subagent failed: Find the bug")},
		{"TaskCreate", `{"subject":"Port labels"}`,
			toollabel.New(toollabel.KindTodo, "Creating task: Port labels", "Created task", "Task creation attempted")},
		{"TaskCreate", `{}`,
			toollabel.New(toollabel.KindTodo, "Creating task: task", "Created task", "Task creation attempted")},
		{"TaskUpdate", `{"taskId":"7","subject":"Write tests"}`,
			toollabel.New(toollabel.KindTodo, "Updating task Write tests", "Updated task", "Task update attempted")},
		{"TaskUpdate", `{"taskId":"7"}`,
			toollabel.New(toollabel.KindTodo, "Updating task #7", "Updated task", "Task update attempted")},
		{"TaskUpdate", `{}`,
			toollabel.New(toollabel.KindTodo, "Updating task #task", "Updated task", "Task update attempted")},
		{"TodoWrite", `{"todos":[{},{}]}`,
			toollabel.New(toollabel.KindTodo, "Updating 2 todos", "Updated 2 todos", "Updating todos attempted")},
		{"AskUserQuestion", `{"questions":[{"header":"Scope","question":"Which?"}]}`,
			toollabel.New(toollabel.KindQuestion, "Scope", "Answered question", "Question attempted")},
		{"ToolSearch", `{"query":"select:WebFetch"}`,
			toollabel.New(toollabel.KindFetch, "Enabling Web Fetch", "Enabled Web Fetch", "Tool enable attempted")},
		{"EnterPlanMode", `{}`,
			toollabel.New(toollabel.KindTodo, "Entering plan mode", "Planning the approach", "Plan mode attempted")},
		{"ExitPlanMode", `{"plan":"…"}`,
			toollabel.New(toollabel.KindTodo, "Finishing the plan", "Presented plan for approval", "Plan attempted")},
		{"Skill", `{"skill":"swift-ui"}`,
			toollabel.New(toollabel.KindSkill, "Loading skill: swift-ui", "Loaded skill: swift-ui", "Skill load attempted")},
		{"Monitor", `{}`,
			toollabel.New(toollabel.KindWatch, "Watching a background task", "Watched a background task", "Watching failed")},
		{"TaskOutput", `{}`,
			toollabel.New(toollabel.KindRead, "Reading background output", "Read background output", "Reading output failed")},
		{"TaskStop", `{}`,
			toollabel.New(toollabel.KindStop, "Stopping a background task", "Stopped a background task", "Stopping failed")},
		{"SendMessage", `{"to":"reviewer"}`,
			toollabel.New(toollabel.KindMessage, "Messaging reviewer", "Messaged reviewer", "Messaging failed")},
		{"SendMessage", `{}`,
			toollabel.New(toollabel.KindMessage, "Messaging another agent", "Messaged another agent", "Messaging failed")},
		{"ListAgents", `{}`,
			toollabel.New(toollabel.KindAgents, "Listing agents", "Listed agents", "Listing agents failed")},
		{"ScheduleWakeup", `{}`,
			toollabel.New(toollabel.KindSchedule, "Scheduling a wake-up", "Scheduled a wake-up", "Scheduling failed")},
		{"LSP", `{}`,
			toollabel.New(toollabel.KindCode, "Asking the language server", "Asked the language server", "Language server failed")},
		{"PushNotification", `{}`,
			toollabel.New(toollabel.KindNotify, "Sending a notification", "Sent a notification", "Notification failed")},
		{"mcp__repogo__memory", `{}`,
			toollabel.New(toollabel.KindMCP, "Memory · repogo", "Memory · repogo", "Memory attempted")},
		{"NotebookEdit", `{}`,
			toollabel.New(toollabel.KindTool, "Running Notebook Edit", "Ran Notebook Edit", "Notebook Edit attempted")},
	} {
		got := toolLabel(tc.name, tc.input)
		if got != tc.want {
			t.Errorf("%s %s:\n got %+v\nwant %+v", tc.name, tc.input, got, tc.want)
		}
	}
}

// The chat lane's row: labels on a named call, plus what the chat reads
// without opening it.
func TestToolRow(t *testing.T) {
	p := &Provider{}
	row := p.ToolRow(agent.ToolCall{CallID: "c1", Name: "TodoWrite",
		Input:  json.RawMessage(`{"todos":[{"content":"Port labels","status":"in_progress","id":"1"}]}`),
		Output: "Todos have been modified successfully."})
	if row.Name != "TodoWrite" || row.Labels == nil || row.Labels.Completed != "Updated 1 todo" ||
		len(row.Todos) != 1 || row.Todos[0].Content != "Port labels" || row.Todos[0].Status != "in_progress" {
		t.Errorf("TodoWrite: %+v", row)
	}

	row = p.ToolRow(agent.ToolCall{Name: "Agent",
		Input: json.RawMessage(`{"description":"Audit the relay","subagent_type":"Explore","prompt":"…"}`)})
	if row.SubagentType != "Explore" || row.Labels.Active != "Running Audit the relay" || row.Background {
		t.Errorf("Agent: %+v", row)
	}

	row = p.ToolRow(agent.ToolCall{Name: "Edit", Input: json.RawMessage(`{"file_path":"/repo/Chat.swift"}`)})
	if row.File != "Chat.swift" || row.Kind != toollabel.KindEdit {
		t.Errorf("Edit: %+v", row)
	}

	// A result row names no tool; a background launch is read from its output.
	row = p.ToolRow(agent.ToolCall{CallID: "c2", Output: "Async agent launched successfully. agentId: …"})
	if !row.Background || row.Labels != nil || row.Name != "" {
		t.Errorf("result row: %+v", row)
	}
}
