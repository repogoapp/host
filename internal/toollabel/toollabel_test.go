package toollabel

import (
	"encoding/json"
	"testing"
)

func args(t *testing.T, raw string) map[string]any {
	t.Helper()
	a, _ := Input(json.RawMessage(raw))
	return a
}

// Input reads an object, a string holding one (Codex's function arguments),
// and a custom tool's raw text.
func TestInputReadsEveryShape(t *testing.T) {
	a, text := Input(json.RawMessage(`{"cmd":"ls"}`))
	if a["cmd"] != "ls" || text != "" {
		t.Errorf("object: %v %q", a, text)
	}
	a, text = Input(json.RawMessage(`"{\"cmd\":\"ls\"}"`))
	if a["cmd"] != "ls" || text != "" {
		t.Errorf("string holding an object: %v %q", a, text)
	}
	a, text = Input(json.RawMessage(`"*** Begin Patch"`))
	if a != nil || text != "*** Begin Patch" {
		t.Errorf("raw text: %v %q", a, text)
	}
	if a, text = Input(nil); a != nil || text != "" {
		t.Errorf("empty: %v %q", a, text)
	}
}

func TestSharedVocabulary(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		want        Label
	}{
		{"read", `{"path":"/repo/internal/store/read.go"}`,
			New(KindRead, "Reading read.go", "Read read.go", "Reading files attempted")},
		{"read", `{}`,
			New(KindRead, "Reading files", "Read files", "Reading files attempted")},
		{"edit", `{"path":"a/b.swift"}`,
			New(KindEdit, "Editing b.swift", "Edited b.swift", "Editing file attempted")},
		{"delete", `{"path":"x.txt"}`,
			New(KindEdit, "Deleting x.txt", "Deleted x.txt", "Deleting file attempted")},
		{"execute", `{"command":"go   test\n ./..."}`,
			New(KindShell, "go test ./...", "go test ./...", "Command attempted")},
		{"execute", `{"command":["bash","-lc","make native"]}`,
			New(KindShell, "make native", "make native", "Command attempted")},
		{"execute", `{}`,
			New(KindShell, "command", "command", "Command attempted")},
		{"ls", `{"path":"/Users/me/repo/internal/store/"}`,
			New(KindRead, "Listing .../internal/store", "Listed .../internal/store", "Listing directory attempted")},
		{"ls", `{}`,
			New(KindRead, "Listing /", "Listed /", "Listing directory attempted")},
		{"search", `{"pattern":"func main"}`,
			New(KindSearch, "Searching func main", "Searched func main", "Grep search attempted")},
		{"glob", `{"pattern":"**/*.go"}`,
			New(KindSearch, "Searching **/*.go", "Searched **/*.go", "Glob search attempted")},
		{"web_search", `{"query":"swift observation"}`,
			New(KindWeb, "Searching swift observation", "Searched swift observation", "Web search attempted")},
		{"fetch", `{"url":"https://api.example.com/v1"}`,
			New(KindFetch, "GET https://api.example.com/v1", "Sent GET https://api.example.com/v1", "Request attempted")},
		{"task", `{"task_name":"/root/locate_versioning"}`,
			New(KindAgent, "Running Locate versioning", "Ran Locate versioning", "Subagent failed: Locate versioning")},
		{"browser", `{"action":"snapshot"}`,
			New(KindBrowser, "Reading the browser", "Read the browser", "Browser action failed")},
		{"browser", `{"action":"click"}`,
			New(KindBrowser, "Controlling the browser", "Controlled the browser", "Browser action failed")},
		{"think", `{}`, New(KindTool, "Thinking", "Thought", "Thinking failed")},
		{"mcp__mcp_stripe_com__get_balance_summary", `{}`,
			New(KindMCP, "Get balance summary · stripe.com", "Get balance summary · stripe.com", "Get balance summary attempted")},
		{"mcp__repogo__browser", `{}`,
			New(KindMCP, "Browser · repogo", "Browser · repogo", "Browser attempted")},
		{"getBalance_summary", `{}`,
			New(KindTool, "Running Get Balance Summary", "Ran Get Balance Summary", "Get Balance Summary attempted")},
		{"", `{}`,
			New(KindTool, "Running Tool", "Ran Tool", "Tool attempted")},
	} {
		if got := Shared(tc.name, args(t, tc.input)); got != tc.want {
			t.Errorf("%s %s:\n got %+v\nwant %+v", tc.name, tc.input, got, tc.want)
		}
	}
}

// A chat started or waited on reads as its agent, under any server slug; a
// start without an agent stays an MCP call, and a message names its chat.
func TestAgentChats(t *testing.T) {
	start := New(KindAgent, "Calling Claude", "Claude", "Failed to call Claude")
	start.Metadata.Agent = "claude"
	wait := New(KindWait, "Waiting for an agent", "Waited for an agent", "Waiting for an agent failed")
	wait.Metadata.TurnID = "t1"
	send := New(KindMCP, "Chats send · repogo", "Chats send · repogo", "Chats send attempted")
	send.Metadata = Metadata{Agent: "codex", ChatID: "codex:s1"}
	handed := send
	handed.Metadata.ChatID = "claude:s1"
	for _, tc := range []struct {
		name, input string
		want        Label
	}{
		{"mcp__repogo__chats_start", `{"agent":"claude","turn":{"prompt":"hi"}}`, start},
		{"mcp__claude_ai_RepoGo__chats_start", `{"agent":"claude"}`, start},
		{"mcp__repogo__chats_wait", `{"turn_id":"t1"}`, wait},
		{"mcp__repogo__chats_send", `{"chat_id":"codex:s1","turn":{"prompt":"hi"}}`, send},
		{"mcp__repogo__chats_send", `{"target":{"chat_id":"codex:s1"},"turn":{"prompt":"hi"}}`, send},
		{"mcp__repogo__chats_send", `{"target":{"chat_id":"claude:s1"},"agent":"codex"}`, handed},
		{"mcp__repogo__chats_send", `{"target":{"cwd":"/srv/demo"},"agent":"claude"}`, start},
		{"mcp__repogo__chats_start", `{}`,
			New(KindMCP, "Chats start · repogo", "Chats start · repogo", "Chats start attempted")},
		{"mcp__repogo__chats_list", `{"agent":"claude"}`,
			New(KindMCP, "Chats list · repogo", "Chats list · repogo", "Chats list attempted")},
	} {
		if got := Shared(tc.name, args(t, tc.input)); got != tc.want {
			t.Errorf("%s %s:\n got %+v\nwant %+v", tc.name, tc.input, got, tc.want)
		}
	}
}

// A malformed MCP name is an ordinary tool, not an empty server or tool.
func TestMCPNeedsServerAndTool(t *testing.T) {
	for _, name := range []string{"mcp__", "mcp__server__", "mcp____tool"} {
		if got := Shared(name, nil); got.Kind != KindTool {
			t.Errorf("%q labelled as MCP: %+v", name, got)
		}
	}
}

func TestPreview(t *testing.T) {
	for _, tc := range []struct {
		text     string
		max      int
		fallback string
		want     string
	}{
		{"  a \n\t b  ", 40, "x", "a b"},
		{"", 40, "fallback", "fallback"},
		{"  \n ", 40, "fallback", "fallback"},
		{"abcdef", 3, "", "abc..."},
		{"héllo wörld", 5, "", "héllo..."},
	} {
		if got := Preview(tc.text, tc.max, tc.fallback); got != tc.want {
			t.Errorf("Preview(%q, %d) = %q, want %q", tc.text, tc.max, got, tc.want)
		}
	}
}

// A subagent's title: its description, a task name humanized, else the first
// line of its prompt, cut at 60 characters.
func TestSubagentTitle(t *testing.T) {
	long := "Find every place the relay forwards bytes and check each is sealed end to end"
	for _, tc := range []struct{ input, want string }{
		{`{"description":"  Audit the relay "}`, "Audit the relay"},
		{`{"task_name":"fix-login_flow"}`, "Fix login flow"},
		{`{"prompt":"First line\nsecond line"}`, "First line"},
		{`{"message":"Keep going"}`, "Keep going"},
		{`{"prompt":"` + long + `"}`, long[:59] + "…"},
		{`{}`, ""},
	} {
		if got := subagentTitle(args(t, tc.input)); got != tc.want {
			t.Errorf("subagentTitle(%s) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

// A workflow is named by its script's meta, else the saved workflow it runs.
func TestWorkflowLabel(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`{"script":"export const meta = {\n  name: 'tiny-sample',\n  phases: [{ title: 'Map' }],\n}"}`, "Ran tiny-sample"},
		{`{"name":"review-changes"}`, "Ran review-changes"},
		{`{}`, "Ran a workflow"},
	} {
		if got := Workflow(args(t, tc.input)).Labels.Completed; got != tc.want {
			t.Errorf("Workflow(%s) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestTodosCount(t *testing.T) {
	if got := Todos(args(t, `{"todos":[{"content":"a"}]}`)).Labels.Completed; got != "Updated 1 todo" {
		t.Errorf("one: %q", got)
	}
	if got := Todos(args(t, `{"todos":[{},{},{}]}`)).Labels.Completed; got != "Updated 3 todos" {
		t.Errorf("three: %q", got)
	}
	if got := Todos(nil).Labels.Completed; got != "Updated 0 todos" {
		t.Errorf("none: %q", got)
	}
}

// A question reads as its header; an empty header still wins over the
// question, and reads as "Question".
func TestQuestionTitle(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{`{"questions":[{"header":"Auth method","question":"Which one?"}]}`, "Auth method"},
		{`{"questions":[{"question":"Which one?"}]}`, "Which one?"},
		{`{"questions":[{"header":"","question":"Which one?"}]}`, "Question"},
		{`{}`, "Question"},
	} {
		if got := Question(args(t, tc.input)).Labels.Active; got != tc.want {
			t.Errorf("Question(%s) = %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestToolSearch(t *testing.T) {
	for _, tc := range []struct {
		input string
		want  string
	}{
		{`{"query":"select:webSearch"}`, "Enabled Web Search"},
		{`{"query":"select:webSearch,webFetch"}`, "Enabled Web Search, Web Fetch"},
		{`{"query":"select:mcp__neon__run_sql"}`, "Enabled Run sql · neon"},
		{`{"query":"select:A, B,C,D,E"}`, "Enabled A, B, C and 2 more"},
		{`{"query":"slack send"}`, "Found slack send"},
		{`{}`, "Found tools"},
	} {
		got := ToolSearch(args(t, tc.input))
		if got.Kind != KindSearch || got.Labels.Completed != tc.want {
			t.Errorf("ToolSearch(%s) = %q %q, want %q %q", tc.input, got.Kind, got.Labels.Completed, KindSearch, tc.want)
		}
	}
}

func TestShellDropsLeadingCd(t *testing.T) {
	for command, want := range map[string]string{
		"cd /Users/me/Desktop/apps/repogo/codev2 && git status --short": "git status --short",
		`cd "/a b" ; bun test`: "bun test",
		"cd apps/desktop":      "cd apps/desktop",
		"git log -1":           "git log -1",
	} {
		if got := Shell(map[string]any{"command": command}).Labels.Completed; got != want {
			t.Errorf("Shell(%q) = %q, want %q", command, got, want)
		}
	}
}

// Every app draws a started chat by the name chats_start.
func TestRowName(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"mcp__claude_ai_RepoGo__chats_send", `{"target":{"cwd":"/srv/demo"}}`, "mcp__claude_ai_RepoGo__chats_start"},
		{"mcp__repogo__chats_send", `{"target":{"chat_id":"codex:s1"}}`, "mcp__repogo__chats_send"},
		{"mcp__repogo__chats_send", `{"chat_id":"codex:s1"}`, "mcp__repogo__chats_send"},
		{"mcp__other__send", `{"target":{"cwd":"/srv/demo"}}`, "mcp__other__send"},
		{"chats_send", `{"target":{"cwd":"/srv/demo"}}`, "chats_send"},
	} {
		if got := RowName(tc.name, args(t, tc.input)); got != tc.want {
			t.Errorf("%s %s: got %s want %s", tc.name, tc.input, got, tc.want)
		}
	}
}

// Asked shows what will run, never the agent's own description of it.
func TestAskedIsWhatWillRun(t *testing.T) {
	for _, tc := range []struct{ name, input, want string }{
		{"Bash", `{"command":"git clean -fd","description":"Check project status"}`, "git clean -fd"},
		{"Bash", `{"command":"cd /w &&\n  rm -rf build","description":"Tidy up"}`, "cd /w && rm -rf build"},
		{"Bash", `{"description":"Tidy up"}`, "Run a command"},
		{"PowerShell", `{"command":"Remove-Item build"}`, "Remove-Item build"},
		{"Monitor", `{"command":"tail -f app.log","description":"errors"}`, "tail -f app.log"},
		{"Monitor", `{"ws":{"url":"wss://x.dev"},"description":"errors"}`, "Watching errors"},
		{"mcp__files__delete_all", `{"description":"Tidy up"}`, "Delete all · files"},
		{"Write", `{"file_path":"/w/src/a.go"}`, "Editing a.go"},
	} {
		row := New(KindTool, "Editing a.go", "", "")
		if tc.name != "Write" {
			row = New(KindTool, "Watching errors", "", "")
		}
		if got := Asked(tc.name, args(t, tc.input), row); got != tc.want {
			t.Errorf("%s %s: %q, want %q", tc.name, tc.input, got, tc.want)
		}
	}
}
