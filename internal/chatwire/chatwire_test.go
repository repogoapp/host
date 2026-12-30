package chatwire

import (
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/toollabel"
)

// fake labels every named call "Ran <name>", so the tests see what the
// builder adds around a provider's row.
type fake struct{ kind agent.Kind }

func (f fake) Kind() agent.Kind { return f.kind }

// Resolve names an "exec" call for the one tool it runs, as Codex's cells.
func (f fake) Resolve(call agent.ToolCall) agent.ToolCall {
	if call.Name == "exec" {
		call.Name, call.Input = "exec_command", json.RawMessage(`{"cmd":"ls"}`)
	}
	return call
}

func (f fake) ToolRow(call agent.ToolCall) Tool {
	if call.Name == "" {
		return Tool{}
	}
	args, _ := toollabel.Input(call.Input)
	return Labeled(call.Name, toollabel.New(toollabel.KindShell, "Running "+call.Name, "Ran "+call.Name, "Failed"), args)
}

func toolRow(t *testing.T, kind string, call agent.ToolCall) store.Message {
	t.Helper()
	b, err := json.Marshal(call)
	if err != nil {
		t.Fatal(err)
	}
	return store.Message{Kind: kind, Tool: string(b)}
}

func TestPageCarriesLabelsNotPayloads(t *testing.T) {
	b := New([]Labeler{fake{"claude"}})
	page := b.Page(store.Page{
		ChatID: "claude:s1", Cwd: "/repo", Agent: "claude", Generation: 3,
		EventCount: 9, NextIndex: 9, FirstIndex: 6, HasBefore: true,
		Events: []store.Message{
			{Index: 6, Kind: "text", Turn: "t1", Text: "Looking.", At: 100},
			toolRow(t, "tool_call", agent.ToolCall{CallID: "c1", Name: "Read",
				Input: json.RawMessage(`{"file_path":"/repo/secret/main.go"}`)}),
			toolRow(t, "tool_result", agent.ToolCall{CallID: "c1", Output: "package main // the file's contents"}),
		},
	})

	want := Page{
		ChatID: "claude:s1", Cwd: "/repo", Agent: "claude", Generation: 3,
		EventCount: 9, NextIndex: 9, FirstIndex: 6, HasBefore: true,
		Events: []Message{
			{Index: 6, Kind: "text", Turn: "t1", Text: "Looking.", At: 100},
			{Kind: "tool_call", Tool: &Tool{CallID: "c1", Name: "Read", State: StateRunning, Kind: toollabel.KindShell, Icon: "terminal",
				Labels: &toollabel.Lines{Active: "Running Read", Completed: "Ran Read", Error: "Failed"}, File: "main.go"}},
			{Kind: "tool_result", Tool: &Tool{CallID: "c1", State: StateCompleted}},
		},
	}
	if !reflect.DeepEqual(page, want) {
		t.Fatalf("got %+v\nwant %+v", page, want)
	}

	// Neither the input nor the output leaves the host.
	wire, err := json.Marshal(page)
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"secret/main.go", "file's contents", `"input"`, `"output"`} {
		if strings.Contains(string(wire), leak) {
			t.Errorf("page carries %q: %s", leak, wire)
		}
	}
}

// A call row is running until it carries output; a result row is done; an
// error from either is failed.
func TestState(t *testing.T) {
	for _, tc := range []struct {
		kind string
		call agent.ToolCall
		want State
	}{
		{"tool_call", agent.ToolCall{Name: "Bash"}, StateRunning},
		{"tool_call", agent.ToolCall{Name: "Bash", Output: "ok"}, StateCompleted},
		{"tool_call", agent.ToolCall{Name: "Bash", Output: "boom", IsError: true}, StateFailed},
		{"tool_result", agent.ToolCall{}, StateCompleted},
		{"tool_result", agent.ToolCall{Output: "denied", IsError: true}, StateFailed},
	} {
		got := New(nil).Messages("claude", []store.Message{toolRow(t, tc.kind, tc.call)})[0].Tool.State
		if got != tc.want {
			t.Errorf("%s %+v: got %s, want %s", tc.kind, tc.call, got, tc.want)
		}
	}
}

// An agent this host doesn't register still gets the shared vocabulary.
func TestUnknownAgentGetsSharedLabels(t *testing.T) {
	rows := New(nil).Messages("gemini", []store.Message{
		toolRow(t, "tool_call", agent.ToolCall{CallID: "c", Name: "read", Input: json.RawMessage(`{"path":"a/b.go"}`)}),
		toolRow(t, "tool_result", agent.ToolCall{CallID: "c", Output: "x"}),
	})
	call := rows[0].Tool
	if call.Name != "read" || call.Icon != "doc.text.magnifyingglass" || call.Labels.Completed != "Read b.go" || call.File != "b.go" {
		t.Errorf("call row: %+v %+v", call, call.Labels)
	}
	if result := rows[1].Tool; result.Labels != nil || result.Name != "" {
		t.Errorf("an unnamed result row was labelled: %+v", result)
	}
}

// A browser call's recording comes from its output, on whichever row
// carries it.
func TestRecordingID(t *testing.T) {
	rows := New(nil).Messages("claude", []store.Message{
		toolRow(t, "tool_result", agent.ToolCall{CallID: "c", Output: `{"ok":true,"recordingId":"rec-1"}`}),
		toolRow(t, "tool_result", agent.ToolCall{CallID: "d", Output: "no recording here"}),
		toolRow(t, "tool_result", agent.ToolCall{CallID: "e", Output: "recordingId mentioned in prose"}),
		toolRow(t, "tool_result", agent.ToolCall{CallID: "f", Output: "Script completed\nWall time 0.3 seconds\nOutput:\n" +
			`{"content":[{"type":"text","text":"{\n  \"action\": \"navigate\",\n  \"recordingId\": \"rec-2\"\n}"}]}`}),
	})
	for i, want := range []string{"rec-1", "", "", "rec-2"} {
		if got := rows[i].Tool.RecordingID; got != want {
			t.Errorf("row %d: recording %q, want %q", i, got, want)
		}
	}
}

// A started chat's agent comes from the call's input, and its model and turn
// from the answer, on whichever row carries it.
func TestMetadata(t *testing.T) {
	start := json.RawMessage(`{"agent":"claude"}`)
	answer := `{"turn_id":"t1","state":"running","agent":"claude","model_label":"Haiku 5.5"}`
	whole := &toollabel.Metadata{Agent: "claude", ModelLabel: "Haiku 5.5", TurnID: "t1"}
	for name, tc := range map[string]struct {
		call agent.ToolCall
		want *toollabel.Metadata
	}{
		"the call":          {agent.ToolCall{Name: "mcp__repogo__chats_start", Input: start}, &toollabel.Metadata{Agent: "claude"}},
		"its result":        {agent.ToolCall{Output: answer}, whole},
		"both on one row":   {agent.ToolCall{Name: "mcp__repogo__chats_start", Input: start, Output: `{"turn_id":"t1","model_label":"Haiku 5.5"}`}, whole},
		"a Codex code cell": {agent.ToolCall{Output: "Script completed\nOutput:\n" + `{"content":[{"type":"text","text":` + strconv.Quote(answer) + `}]}`}, whole},
		"a wait's chat":     {agent.ToolCall{Output: `{"turn_id":"t1","chat_id":"codex:s1","reply":"Done"}`}, &toollabel.Metadata{TurnID: "t1", ChatID: "codex:s1"}},
		"a chat's own row":  {agent.ToolCall{Output: `{"agent":"claude","model_label":"Haiku 5.5"}`}, nil},
		"a code cell's list": {agent.ToolCall{Output: "Script completed\nOutput:\n" +
			`[{"type":"text","text":"{\n  \"turn_id\": \"t1\",\n  \"model_label\": \"Haiku 5.5\"\n}"}]` + "\nstarted"},
			&toollabel.Metadata{TurnID: "t1", ModelLabel: "Haiku 5.5"}},
		"turn_id in prose":   {agent.ToolCall{Output: "the turn_id is t1"}, nil},
		"a browser's answer": {agent.ToolCall{Output: `{"recordingId":"rec-1"}`}, nil},
	} {
		row := New(nil).Messages("claude", []store.Message{toolRow(t, "tool_result", tc.call)})[0]
		if !reflect.DeepEqual(row.Tool.Metadata, tc.want) {
			t.Errorf("%s: %+v, want %+v", name, row.Tool.Metadata, tc.want)
		}
	}
}

// A row whose stored tool isn't JSON keeps its place without a tool.
func TestMalformedToolIsDropped(t *testing.T) {
	rows := New(nil).Messages("claude", []store.Message{{Index: 4, Kind: "tool_call", Tool: "{not json"}})
	if rows[0].Tool != nil || rows[0].Index != 4 {
		t.Errorf("got %+v", rows[0])
	}
}

func TestTodos(t *testing.T) {
	args := map[string]any{"todos": []any{
		map[string]any{"content": "Port labels", "status": "completed", "id": "a"},
		map[string]any{"text": "  Write tests  ", "status": "in_progress"},
		map[string]any{"status": "pending"},
		"not an item",
	}}
	want := []Todo{
		{ID: "a", Content: "Port labels", Status: "completed"},
		{ID: "1-Write tests", Content: "Write tests", Status: "in_progress"},
		{ID: "2-Todo 3", Content: "Todo 3", Status: "pending"},
	}
	if got := Todos("Todos have been modified successfully.", args); !reflect.DeepEqual(got, want) {
		t.Errorf("from input: got %+v\nwant %+v", got, want)
	}

	// Codex's update_plan: `plan: [{step, status}]`; a list in the output wins.
	plan := map[string]any{"plan": []any{map[string]any{"step": "Read", "status": "completed"}}}
	if got := Todos("", plan); !reflect.DeepEqual(got, []Todo{{ID: "0-Read", Content: "Read", Status: "completed"}}) {
		t.Errorf("plan: %+v", got)
	}
	if got := Todos(`{"items":[{"title":"From output"}]}`, plan); len(got) != 1 || got[0].Content != "From output" {
		t.Errorf("output first: %+v", got)
	}
	if got := Todos("", nil); got != nil {
		t.Errorf("none: %+v", got)
	}
}

func TestFile(t *testing.T) {
	for _, tc := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"file_path": "/repo/apps/App.swift"}, "App.swift"},
		{map[string]any{"filePath": "a/b.ts"}, "b.ts"},
		{map[string]any{"path": "  "}, ""},
		{map[string]any{"path": " ", "file": "notes.md"}, "notes.md"},
		{map[string]any{"command": "ls"}, ""},
	} {
		if got := fileName(tc.args); got != tc.want {
			t.Errorf("fileName(%v) = %q, want %q", tc.args, got, tc.want)
		}
	}
}

// A sheet's call is its rows merged: name and input from the call, output
// and state from the result; the agent resolves what the call ran.
func TestDetails(t *testing.T) {
	b := New([]Labeler{fake{"codex"}})
	rows := []store.Message{
		toolRow(t, "tool_call", agent.ToolCall{CallID: "a", Name: "Read", Input: json.RawMessage(`{"file_path":"go.mod"}`)}),
		toolRow(t, "tool_call", agent.ToolCall{CallID: "b", Name: "Bash", Input: json.RawMessage(`{"command":"make"}`)}),
		toolRow(t, "tool_result", agent.ToolCall{CallID: "a", Output: "module x"}),
		toolRow(t, "tool_call", agent.ToolCall{CallID: "c", Name: "Bash", Output: "boom", IsError: true}),
		toolRow(t, "tool_call", agent.ToolCall{CallID: "d", Name: "exec", Input: json.RawMessage(`"script"`)}),
		toolRow(t, "tool_result", agent.ToolCall{Output: "no call id"}),
	}
	want := []ToolDetail{
		{CallID: "a", Name: "Read", State: StateCompleted, Input: json.RawMessage(`{"file_path":"go.mod"}`), Output: "module x"},
		{CallID: "b", Name: "Bash", State: StateRunning, Input: json.RawMessage(`{"command":"make"}`)},
		{CallID: "c", Name: "Bash", State: StateFailed, Output: "boom"},
		{CallID: "d", Name: "exec_command", State: StateRunning, Input: json.RawMessage(`{"cmd":"ls"}`)},
	}
	if got := b.Details("codex", rows); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

// A long output is cut to MaxOutput, whole characters only.
func TestDetailOutputIsCut(t *testing.T) {
	long := strings.Repeat("é", MaxOutput) // two bytes each
	got := New(nil).Details("claude", []store.Message{
		toolRow(t, "tool_result", agent.ToolCall{CallID: "a", Output: long}),
	})[0]
	if len(got.Output) != MaxOutput || !utf8.ValidString(got.Output) {
		t.Errorf("output %d bytes (valid %v)", len(got.Output), utf8.ValidString(got.Output))
	}
}

// A tool's output is not on the chat lane, so a row whose output alone
// changed reaches a phone as the same row; what the output decides does not.
func TestSameRow(t *testing.T) {
	b := New([]Labeler{fake{kind: "claude"}})
	result := func(call agent.ToolCall) store.Message {
		m := toolRow(t, "tool_result", call)
		m.Index, m.At = 2, 30
		return m
	}
	launched := result(agent.ToolCall{CallID: "c", Output: "Async agent launched successfully."})
	for _, tc := range []struct {
		name string
		new  store.Message
		same bool
	}{
		{"a late output", result(agent.ToolCall{CallID: "c", Output: "Found two bugs."}), true},
		{"a late output that failed", result(agent.ToolCall{CallID: "c", Output: "It crashed.", IsError: true}), false},
		{"a recording in the output", result(agent.ToolCall{CallID: "c", Output: `{"recordingId":"r1"}`}), false},
		{"another call", result(agent.ToolCall{CallID: "d", Output: "Found two bugs."}), false},
	} {
		if got := b.SameRow("claude", launched, tc.new); got != tc.same {
			t.Errorf("%s: same = %v, want %v", tc.name, got, tc.same)
		}
	}
	moved := launched
	moved.At = 31
	if b.SameRow("claude", launched, moved) {
		t.Error("a row with another time read as the same row")
	}
}

// A row sends its kind, and the kind's SF Symbol for apps that read only the
// icon; a kind those apps' hosts never named reads as a wrench.
func TestToolSendsKindAndLegacyIcon(t *testing.T) {
	row := Labeled("Bash", toollabel.New(toollabel.KindShell, "a", "b", "c"), nil)
	b, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	if want := `"kind":"shell","icon":"terminal"`; !strings.Contains(string(b), want) {
		t.Errorf("got %s, want it to hold %s", b, want)
	}
	for kind, want := range map[toollabel.Kind]string{
		toollabel.KindEdit: "square.and.pencil", toollabel.KindMCP: "powerplug.fill", "teleport": "wrench.and.screwdriver",
	} {
		if got := legacyIcon(kind); got != want {
			t.Errorf("legacyIcon(%s) = %s, want %s", kind, got, want)
		}
	}
}

// A chat_event row leaves as a typed event with its title, not its stored text;
// a type this build doesn't name keeps only the type.
func TestChatEvent(t *testing.T) {
	b := New(nil)
	send := func(text string) Message {
		return b.Messages("claude", []store.Message{{Index: 3, Kind: "chat_event", Text: text, At: 30}})[0]
	}
	m := send(`{"type":"fork","data":{"from_chat":"claude:a","mid_reply":true}}`)
	if m.Text != "" || m.Event == nil || m.Event.Type != store.ChatEventFork || m.Event.Title == "" ||
		*m.Event.Fork != (store.ForkEvent{FromChat: "claude:a", MidReply: true}) {
		t.Errorf("fork sent as %+v", m)
	}
	if m := send(`{"type":"later","data":{}}`); m.Event == nil || m.Event.Type != "later" || m.Event.Fork != nil {
		t.Errorf("unknown type sent as %+v", m.Event)
	}
	if m := send("not json"); m.Event != nil || m.Text != "" {
		t.Errorf("malformed event sent as %+v", m)
	}
}

func BenchmarkMessages(b *testing.B) {
	call, err := json.Marshal(agent.ToolCall{CallID: "c", Name: "Read", Input: json.RawMessage(`{"file_path":"/a/b.go"}`),
		Output: strings.Repeat("\tif x := \"y\"; ok {\n", 1000)})
	if err != nil {
		b.Fatal(err)
	}
	rows := make([]store.Message, 50)
	for i := range rows {
		rows[i] = store.Message{Index: i, Kind: string(agent.EventToolResult), Tool: string(call)}
	}
	builder := New(nil)
	b.ReportAllocs()
	for b.Loop() {
		builder.Messages("claude", rows)
	}
}

func TestJoinedToolsUseTheOriginalProvider(t *testing.T) {
	b := New([]Labeler{fake{agent.KindCodex}})
	call := store.RecordedTool{ToolCall: agent.ToolCall{CallID: "1:x", Name: "exec"}, Source: agent.KindCodex}
	tool, err := json.Marshal(call)
	if err != nil {
		t.Fatal(err)
	}
	rows := []store.Message{{Kind: string(agent.EventToolCall), Tool: string(tool)}}
	label := b.Messages(agent.KindClaude, rows)[0].Tool
	if label == nil || label.Kind != toollabel.KindShell || label.CallID != "1:x" {
		t.Fatalf("label: %+v", label)
	}
	if detail := b.Details(agent.KindClaude, rows); len(detail) != 1 || detail[0].Name != "exec_command" {
		t.Fatal(detail)
	}
}

func TestSwitchEventModelsAndLegacyTitle(t *testing.T) {
	b := New(nil)
	b.ModelLabel = func(kind agent.Kind, id string) string { return string(kind) + " " + id }
	rows := b.Messages(agent.KindClaude, []store.Message{
		{Kind: "chat_event", Text: `{"type":"switch_agent","data":"codex"}`},
		{Kind: "chat_event", Text: `{"type":"switch_agent","data":{"from":{"agent":"claude","model":"opus"},"to":{"agent":"codex","model":"gpt"}}}`},
	})
	old, next := rows[0].Event, rows[1].Event
	if old == nil || old.Switch != nil || old.Title != "Switched to codex" || next == nil || next.Title != old.Title || next.Switch == nil ||
		next.Switch.From.Model != "opus" || next.Switch.To.Model != "gpt" || next.Switch.To.ModelLabel != "codex gpt" {
		t.Fatalf("legacy %+v switch %+v", old, next)
	}
}
