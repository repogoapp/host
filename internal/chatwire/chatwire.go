// Package chatwire is a chat's transcript as the phone receives it. The store
// keeps rows as parsed; this builds what leaves the host on every send, so a
// change here never needs a resync. A tool row carries what the chat draws
// (its name, state, kind, icon and labels, and the few fields the chat reads
// without opening the call), never the call's input or output.
package chatwire

import (
	"cmp"
	"encoding/json"
	"path"
	"reflect"
	"strconv"
	"strings"

	"github.com/bytedance/sonic"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/toollabel"
	"github.com/repogoapp/host/internal/turnsummary"
)

// Page is store.Page with its rows built for the phone: the result of
// chats.messages and the body of chats.appended.
type Page struct {
	ActiveAgent   string `json:"active_agent,omitempty"`
	AgentPosition int    `json:"agent_position,omitempty"`

	ChatID store.ChatID `json:"chat_id"`
	Events []Message    `json:"events" wire:"array"`

	// Where the conversation is happening.
	Cwd   string `json:"cwd"`
	Agent string `json:"agent"`

	// Generation the rows came from; a client holding another refetches from 0.
	Generation int64 `json:"generation"`
	// CacheEpoch names the cache the rows came from, on a subscribe's page
	// only: with Generation and NextIndex it is the cursor a device resumes from.
	CacheEpoch string `json:"cache_epoch,omitempty"`

	// EventCount is the transcript's total; NextIndex is the next `since_index`,
	// FirstIndex the next `before_index`, and HasBefore false once index 0 is here.
	EventCount int  `json:"event_count"`
	NextIndex  int  `json:"next_index"`
	FirstIndex int  `json:"first_index"`
	HasBefore  bool `json:"has_before"`

	// TurnLive is a tail page's word that a turn is running (queued, working
	// or waiting on the user), so a client opening the chat pins its prompt on
	// the first frame rather than after subscribing. Absent on other pages.
	TurnLive bool `json:"turn_live,omitempty"`
}

// Message is one transcript row.
type Message struct {
	Index int    `json:"index"`
	Kind  string `json:"kind"`
	Turn  string `json:"turn,omitempty"`
	Text  string `json:"text,omitempty"`
	Tool  *Tool  `json:"tool,omitempty"`

	// Event is set on a chat_event row: something RepoGo did to the chat.
	Event *ChatEvent `json:"event,omitempty"`

	// Unix milliseconds; zero when the transcript line carried none.
	At int64 `json:"at,omitempty"`
}

// ChatEvent is something RepoGo did to a chat, drawn as one line between its
// messages. A client that doesn't know the type still shows the title.
type ChatEvent struct {
	Type  store.ChatEventType `json:"type"`
	Title string              `json:"title"`

	// Fork is set on type fork.
	Fork   *store.ForkEvent   `json:"fork,omitempty"`
	Switch *store.SwitchEvent `json:"switch,omitempty"`
}

// chatEvent reads a chat_event row's text; nil when it isn't one.
func (b *Builder) chatEvent(text string) *ChatEvent {
	var saved store.ChatEvent
	if json.Unmarshal([]byte(text), &saved) != nil {
		return nil
	}
	out := &ChatEvent{Type: saved.Type}
	switch saved.Type {
	case store.ChatEventSwitch:
		var provider agent.Kind
		if len(saved.Data) > 0 && saved.Data[0] == '{' {
			var change store.SwitchEvent
			if json.Unmarshal(saved.Data, &change) != nil || change.From.Agent == "" || change.To.Agent == "" {
				return nil
			}
			if b.ModelLabel != nil {
				change.From.ModelLabel = b.ModelLabel(change.From.Agent, change.From.Model)
				change.To.ModelLabel = b.ModelLabel(change.To.Agent, change.To.Model)
			}
			out.Switch = &change
			provider = change.To.Agent
		} else if json.Unmarshal(saved.Data, &provider) != nil {
			return nil
		}
		out.Title = "Switched to " + string(provider)
	case store.ChatEventMissing:
		out.Title = "Session history unavailable"
	case store.ChatEventFork:
		out.Fork, out.Title = &store.ForkEvent{}, "Forked from another chat"
		if json.Unmarshal(saved.Data, out.Fork) != nil {
			return nil
		}
		if out.Fork.MidReply {
			out.Title = "Forked while the original was replying"
		}
	}
	return out
}

// Tool is one tool call on the chat lane. A call and its result are two
// rows with the same CallID; the phone merges them.
type Tool struct {
	CallID string `json:"call_id,omitempty"`

	// Name is the tool the call ran, as the chat should read it: a Codex code
	// cell that calls one tool is named for that tool. Empty on a result row
	// that doesn't repeat it.
	Name  string `json:"name,omitempty"`
	State State  `json:"state"`

	// Calls is every tool a Codex code cell that calls several ran, in order,
	// so the chat's summary counts each one instead of one "exec".
	Calls []string `json:"calls,omitempty"`

	// Kind, Icon and Labels are set on a row that names its tool; a result
	// row that doesn't keeps the call row's. Kind (toollabel.Kind) is what the
	// apps draw by; Icon is the same as an SF Symbol, for apps from before it.
	Kind   toollabel.Kind   `json:"kind,omitempty"`
	Icon   string           `json:"icon,omitempty"`
	Labels *toollabel.Lines `json:"labels,omitempty"`

	// Todos is the list a todo tool wrote (Claude's TodoWrite, Codex's
	// update_plan), for the composer's todo strip.
	Todos []Todo `json:"todos,omitempty"`

	// Questions is a non-blocking question's form as the agent wrote it
	// (Codex's request_user_input_async). Blocking questions and approvals
	// come on chats.approval instead.
	Questions json.RawMessage `json:"questions,omitempty"`

	// RecordingID is the browser recording a browser call reported.
	RecordingID string `json:"recording_id,omitempty"`

	// SubagentType is a subagent's type ("Explore"), drawn after its label;
	// Background is set once a subagent was launched to run on its own.
	SubagentType string `json:"subagent_type,omitempty"`
	Background   bool   `json:"background"`

	// fileName is the name of the file the call worked on, for voice progress.
	File string `json:"file,omitempty"`

	// Metadata is split over a call's rows, as each value becomes known; a
	// client merges it value by value.
	Metadata *toollabel.Metadata `json:"metadata,omitempty"`
}

// addMetadata gives the row m's values, over any it has.
func (t *Tool) addMetadata(m toollabel.Metadata) {
	if m == (toollabel.Metadata{}) {
		return
	}
	if t.Metadata != nil {
		m = t.Metadata.With(m)
	}
	t.Metadata = &m
}

// State is where a tool call is: running until its output lands, then
// completed or failed.
type State string

const (
	StateRunning   State = "running"
	StateCompleted State = "completed"
	StateFailed    State = "failed"
)

// Todo is one item of a todo list. Status is as the agent wrote it
// ("in_progress", "completed", …); absent reads as pending.
type Todo struct {
	ID      string `json:"id"`
	Content string `json:"content"`
	Status  string `json:"status,omitempty"`
}

// Labeler is one agent's side of the chat lane. ToolRow fills a row's Name,
// Kind, Icon, Labels and the agent's own fields (the builder adds the rest); Resolve
// is the call as a sheet shows it, a one-tool Codex cell as that tool.
type Labeler interface {
	Kind() agent.Kind
	ToolRow(call agent.ToolCall) Tool
	Resolve(call agent.ToolCall) agent.ToolCall
}

// ToolDetail is one tool call whole, for a sheet that shows it: the reply to
// chats.tools_subscribe and the body of chats.tool.
type ToolDetail struct {
	CallID string          `json:"call_id"`
	Name   string          `json:"name"`
	State  State           `json:"state"`
	Input  json.RawMessage `json:"input,omitempty"`
	Output string          `json:"output,omitempty"`

	// Result is what the agent recorded beyond the output: exit code, time,
	// stderr, a cell's commands, a search's links. Only the sheet gets it.
	Result *agent.ToolResult `json:"result,omitempty"`
}

// MaxOutput is how much of a call's output a sheet gets; a command can print
// megabytes, and the first part is what a phone reads.
const MaxOutput = 256 << 10

// Builder turns stored rows into the chat lane, labelling each tool call by
// the agent the chat belongs to.
type Builder struct {
	ModelLabel func(agent.Kind, string) string
	labelers   map[agent.Kind]Labeler
}

func New(labelers []Labeler) *Builder {
	b := &Builder{labelers: map[agent.Kind]Labeler{}}
	for _, l := range labelers {
		b.labelers[l.Kind()] = l
	}
	return b
}

// Page is p with its rows built for the phone.
func (b *Builder) Page(p store.Page) Page {
	return Page{
		ChatID: p.ChatID, Events: b.Messages(agent.Kind(p.Agent), p.Events),
		Cwd: p.Cwd, Agent: p.Agent, ActiveAgent: p.ActiveAgent, AgentPosition: p.AgentPosition, Generation: p.Generation, CacheEpoch: p.CacheEpoch,
		EventCount: p.EventCount, NextIndex: p.NextIndex, FirstIndex: p.FirstIndex, HasBefore: p.HasBefore,
	}
}

// SameRow reports whether two stored rows reach a phone as the same row, for
// the store's import (store.SameRow). Background is left out: it says a
// launch's first answer is still the call's only one, which the late result
// ends, and a phone reads that from the call's agents (chats.subagents).
func (b *Builder) SameRow(kind string, old, new store.Message) bool {
	rows := b.Messages(agent.Kind(kind), []store.Message{old, new})
	for _, row := range rows {
		if row.Tool != nil {
			row.Tool.Background = false
		}
	}
	return reflect.DeepEqual(rows[0], rows[1])
}

// Messages builds the rows of a chat by agent kind; a subagent's rows are
// labelled by the chat that started it.
func (b *Builder) Messages(kind agent.Kind, rows []store.Message) []Message {
	out := make([]Message, len(rows))
	for i, m := range rows {
		out[i] = Message{Index: m.Index, Kind: m.Kind, Turn: m.Turn, Text: m.Text, At: m.At}
		if m.Kind == string(agent.EventText) {
			// A recap is for the chat list and the voice agent, not the chat.
			out[i].Text = turnsummary.Strip(m.Text)
		}
		if m.Kind == string(agent.EventChatEvent) {
			out[i].Text, out[i].Event = "", b.chatEvent(m.Text)
		}
		if m.Tool == "" {
			continue
		}
		var call store.RecordedTool
		// sonic, since a call's whole output is decoded to send a few of its fields.
		if sonic.UnmarshalString(m.Tool, &call) != nil {
			continue
		}
		tool := b.row(cmp.Or(call.Source, kind), call.ToolCall)
		tool.CallID = call.CallID
		tool.State = state(agent.EventKind(m.Kind), call.ToolCall)
		a := answered(call.Output)
		tool.RecordingID = a.RecordingID
		tool.addMetadata(a.Metadata)
		out[i].Tool = &tool
	}
	return out
}

// HistoryLabel uses the recording provider even after another agent takes over.
func (b *Builder) HistoryLabel(kind agent.Kind, call agent.ToolCall) Tool {
	call.Output, call.Result = "", nil
	return b.row(kind, call)
}

// row asks the chat's agent to name the call; an agent this host no longer
// registers still gets the shared vocabulary.
func (b *Builder) row(kind agent.Kind, call agent.ToolCall) Tool {
	if l, ok := b.labelers[kind]; ok {
		return l.ToolRow(call)
	}
	if call.Name == "" {
		return Tool{}
	}
	args, _ := toollabel.Input(call.Input)
	return Labeled(call.Name, toollabel.Shared(call.Name, args), args)
}

// Details merges one chat's call and result rows (ToolCalls) into a call each,
// in the order they were first seen.
func (b *Builder) Details(kind agent.Kind, rows []store.Message) []ToolDetail {
	var order []string
	calls := map[string]*store.RecordedTool{}
	finished := map[string]bool{}
	for _, m := range rows {
		var row store.RecordedTool
		if json.Unmarshal([]byte(m.Tool), &row) != nil || row.CallID == "" {
			continue
		}
		call, ok := calls[row.CallID]
		if !ok {
			order = append(order, row.CallID)
			call = &store.RecordedTool{ToolCall: agent.ToolCall{CallID: row.CallID}, Source: row.Source}
			calls[row.CallID] = call
		}
		if call.Name == "" {
			call.Name = row.Name
		}
		if len(call.Input) == 0 {
			call.Input = row.Input
		}
		if row.Output != "" {
			call.Output = row.Output
		}
		if row.Result != nil {
			call.Result = row.Result
		}
		call.IsError = call.IsError || row.IsError
		finished[row.CallID] = finished[row.CallID] || agent.EventKind(m.Kind) == agent.EventToolResult
	}
	out := make([]ToolDetail, 0, len(order))
	for _, id := range order {
		call := calls[id]
		out = append(out, b.detail(cmp.Or(call.Source, kind), call.ToolCall, finished[id]))
	}
	return out
}

func (b *Builder) detail(kind agent.Kind, call agent.ToolCall, finished bool) ToolDetail {
	state := StateRunning
	if finished || call.Output != "" {
		state = StateCompleted
		if call.IsError {
			state = StateFailed
		}
	}
	if l, ok := b.labelers[kind]; ok {
		call = l.Resolve(call)
	}
	return ToolDetail{CallID: call.CallID, Name: call.Name, State: state, Input: call.Input, Output: cut(call.Output), Result: capped(call.Result)}
}

// capped is r with its stderr and each command's output cut to MaxOutput,
// copied so the stored call is left whole.
func capped(r *agent.ToolResult) *agent.ToolResult {
	if r == nil {
		return nil
	}
	out := *r
	out.Stderr = cut(out.Stderr)
	out.Commands = make([]agent.ToolCommand, len(r.Commands))
	for i, c := range r.Commands {
		c.Output = cut(c.Output)
		out.Commands[i] = c
	}
	if len(out.Commands) == 0 {
		out.Commands = nil
	}
	return &out
}

// cut is s at most MaxOutput bytes, a rune split at the end dropped.
func cut(s string) string {
	if len(s) <= MaxOutput {
		return s
	}
	return strings.ToValidUTF8(s[:MaxOutput], "")
}

// Labeled is the row for a named call: its name and label, and the file it
// worked on.
func Labeled(name string, label toollabel.Label, args map[string]any) Tool {
	lines := label.Labels
	row := Tool{Name: toollabel.RowName(name, args), Kind: label.Kind, Icon: legacyIcon(label.Kind), Labels: &lines, File: fileName(args)}
	row.addMetadata(label.Metadata)
	return row
}

// state reads a call row as running until it carries output, and a result
// row as done.
func state(kind agent.EventKind, call agent.ToolCall) State {
	if kind == agent.EventToolCall && call.Output == "" {
		return StateRunning
	}
	if call.IsError {
		return StateFailed
	}
	return StateCompleted
}

// answer is what a row takes from the output of RepoGo's own MCP tools: the
// recording a browser call made, or the turn a chats tool answered with.
type answer struct {
	RecordingID string `json:"recordingId"`
	toollabel.Metadata
}

// answered reads output's answer. A Codex code cell prints lines of its own
// around the tool's MCP result, so the result is read from the first `{`,
// `content` and all. The cell may print only the `content` list, which is then
// read from its `[`.
func answered(output string) answer {
	if !strings.Contains(output, "recordingId") && !strings.Contains(output, "turn_id") {
		return answer{}
	}
	var result struct {
		answer
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	var into any = &result
	start := strings.Index(output, "{")
	if start < 0 {
		return answer{}
	}
	if before := strings.TrimSpace(output[:start]); strings.HasSuffix(before, "[") {
		start, into = strings.LastIndex(output[:start], "["), &result.Content
	}
	// A decoder stops at the end of the value, whatever the cell prints next.
	if json.NewDecoder(strings.NewReader(output[start:])).Decode(into) != nil {
		return answer{}
	}
	if result.TurnID == "" {
		// Another tool's JSON may name an agent or a chat too.
		result.Metadata = toollabel.Metadata{}
	}
	if result.answer != (answer{}) {
		return result.answer
	}
	for _, part := range result.Content {
		if a := answered(part.Text); a != (answer{}) {
			return a
		}
	}
	return answer{}
}

// fileName is the name of the file a call's input points at, under any of the
// keys agents use for it.
func fileName(args map[string]any) string {
	for _, key := range []string{"file_path", "filePath", "path", "filename", "file"} {
		if p := strings.TrimSpace(toollabel.String(args, key)); p != "" {
			return path.Base(p)
		}
	}
	return ""
}

// Todos reads a todo list from a call's output, else its input: `todos`,
// `items` or `plan` (Codex's update_plan), each item's text under the first
// key it has.
func Todos(output string, args map[string]any) []Todo {
	var fromOutput map[string]any
	if json.Unmarshal([]byte(output), &fromOutput) == nil {
		if todos := todoList(fromOutput); len(todos) > 0 {
			return todos
		}
	}
	return todoList(args)
}

func todoList(container map[string]any) []Todo {
	var items []any
	for _, key := range []string{"todos", "items", "plan"} {
		if list, ok := container[key].([]any); ok {
			items = list
			break
		}
	}
	var out []Todo
	for i, item := range items {
		fields, ok := item.(map[string]any)
		if !ok {
			continue
		}
		content := ""
		for _, key := range []string{"content", "text", "title", "label", "step"} {
			if content = strings.TrimSpace(toollabel.String(fields, key)); content != "" {
				break
			}
		}
		if content == "" {
			content = "Todo " + strconv.Itoa(i+1)
		}
		id := strings.TrimSpace(toollabel.String(fields, "id"))
		if id == "" {
			id = strconv.Itoa(i) + "-" + content
		}
		out = append(out, Todo{ID: id, Content: content, Status: toollabel.String(fields, "status")})
	}
	return out
}
