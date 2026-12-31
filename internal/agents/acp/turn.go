package acp

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/toollabel"
)

// turnState is one prompt's updates on their way to the phone and the
// transcript. Text streams live as deltas and is written once per message;
// updates and permission requests arrive on different goroutines.
type turnState struct {
	// ctx is the turn's: it ends when the turn is stopped.
	ctx  context.Context
	io   agent.TurnIO
	file *transcript
	// workdir is where the agent runs, for labels naming a file in it.
	workdir string
	// allows reports a tool the turn runs without asking.
	allows func(tool string) bool
	// read is the Config's Tool, when the agent's tools are named by their own
	// names rather than each call's title.
	read func(call agent.ToolCall) (Tool, bool)
	// toolName is the Config's, reading a call's tool from its _meta.
	toolName func(meta, input json.RawMessage) string
	// shows is the Config's; hasTool is set once it has shown a call since the
	// last text, and until then thoughts wait in reasoning.
	shows   func(call agent.ToolCall) bool
	hasTool bool
	// output is the Config's for this chat's session; fills is the results
	// still waiting on it, which the turn lets finish before it ends.
	output func(tool string, input json.RawMessage, sent string) (string, bool)
	fills  sync.WaitGroup
	// usageIn is the Config's Usage with this process's _meta; nil when unset.
	usageIn func(result json.RawMessage) agent.Usage

	mu        sync.Mutex
	text      strings.Builder
	reasoning strings.Builder
	tools     map[string]*toolState
	// order is the tool calls by when they were first seen.
	order []string
	usage agent.Usage
	// steers is the prompts sent into the turn, oldest first, not yet waited
	// on; sealed is set once the turn has its last answer and takes no more.
	steers []<-chan promptAnswer
	sealed bool
}

// steer records a prompt sent into the turn and sends it, under the lock, so
// the turn can't end between the two.
func (t *turnState) steer(text string, send func() <-chan promptAnswer) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sealed {
		return errors.New("the turn has ended")
	}
	t.endRun()
	t.flushText()
	t.write(agent.Event{Kind: agent.EventUserMessage, Text: text})
	t.steers = append(t.steers, send())
	return nil
}

// seal takes the prompts steered in since the last call; none seals the
// turn, so a late steer is sent as a turn of its own.
func (t *turnState) seal() []<-chan promptAnswer {
	t.mu.Lock()
	defer t.mu.Unlock()
	next := t.steers
	t.steers = nil
	if len(next) == 0 {
		t.sealed = true
	}
	return next
}

// toolState is what the agent has said about one tool call so far: ACP sends
// a call, then updates carrying only what changed.
type toolState struct {
	call   agent.ToolCall
	title  string
	name   string
	kind   string
	status string
	// path is the first file the call names, from its locations.
	path      string
	announced bool
	done      bool
}

func (t *turnState) update(u update) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch u.SessionUpdate {
	case updateMessage:
		if text := blockText(u.Content); text != "" {
			t.endRun()
			t.text.WriteString(text)
			t.io.Emit(agent.Event{Kind: agent.EventText, Text: text})
		}
	case updateThought:
		if text := blockText(u.Content); text != "" {
			t.flushText()
			t.reasoning.WriteString(text)
			t.io.Emit(agent.Event{Kind: agent.EventReasoning, Text: text})
		}
	case updateToolCall, updateTool:
		t.tool(u)
	case updateUsage:
		t.usage.ContextUsed, t.usage.ContextSize = u.Used, u.Size
		if u.Cost != nil && strings.EqualFold(u.Cost.Currency, "USD") {
			t.usage.CostUSD = u.Cost.Amount
		}
	}
}

// tool folds an update into its call. The call shows once its input is
// known or it starts, and its result once it ends.
func (t *turnState) tool(u update) {
	st := t.tools[u.ToolCallID]
	if st == nil {
		st = &toolState{call: agent.ToolCall{CallID: u.ToolCallID}, status: statusPending}
		t.tools[u.ToolCallID] = st
		t.order = append(t.order, u.ToolCallID)
	}
	set(&st.title, u.Title)
	set(&st.name, u.Name)
	set(&st.kind, u.Kind)
	set(&st.status, u.Status)
	if len(u.Locations) > 0 && u.Locations[0].Path != "" {
		st.path = u.Locations[0].Path
	}
	if present(u.RawInput) {
		st.call.Input = u.RawInput
	}
	if t.toolName != nil && present(u.Meta) {
		if name := t.toolName(u.Meta, st.call.Input); name != "" {
			st.name = name
		}
	}
	st.call.Name = st.label(t.workdir)
	if t.read != nil && st.name != "" {
		st.call.Name = st.name
	}
	finished := st.status == statusCompleted || st.status == statusFailed
	if !st.announced && (len(st.call.Input) > 0 || st.status != statusPending || finished) {
		t.flushText()
		if t.holding() && t.shows(st.call) {
			t.hasTool = true
		}
		if !t.holding() {
			t.flushReasoning(agent.EventReasoning)
		}
		st.announced = true
		// Only a result row has no input.
		input := st.call.Input
		if len(input) == 0 {
			input = json.RawMessage(`{}`)
		}
		t.record(agent.Event{Kind: agent.EventToolCall, Tool: &agent.ToolCall{CallID: st.call.CallID, Name: st.call.Name, Input: input}})
	}
	if finished && !st.done {
		st.done = true
		result := agent.ToolCall{CallID: st.call.CallID, Name: st.call.Name, Output: toolOutput(u), IsError: st.status == statusFailed}
		if t.output == nil {
			t.record(agent.Event{Kind: agent.EventToolResult, Tool: &result})
			return
		}
		t.complete(st.name, st.call.Input, result)
	}
}

// How long a result waits for the agent's record of it, and how often it
// looks: agy writes its log about when it reports the call done.
const (
	outputWait = 2 * time.Second
	outputPoll = 100 * time.Millisecond
)

// complete records a result once the Config's output has it, under the lock
// when it has it already, else from a goroutine that asks again for a moment.
func (t *turnState) complete(tool string, input json.RawMessage, result agent.ToolCall) {
	if out, ok := t.output(tool, input, result.Output); ok {
		result.Output = capOutput(out)
		t.record(agent.Event{Kind: agent.EventToolResult, Tool: &result})
		return
	}
	t.fills.Add(1)
	go func() {
		defer t.fills.Done()
		for deadline := time.Now().Add(outputWait); time.Now().Before(deadline); {
			time.Sleep(outputPoll)
			if out, ok := t.output(tool, input, result.Output); ok {
				result.Output = capOutput(out)
				break
			}
		}
		t.mu.Lock()
		defer t.mu.Unlock()
		t.record(agent.Event{Kind: agent.EventToolResult, Tool: &result})
	}()
}

// set takes a field an update changed; absent or empty leaves it.
func set(field *string, value *string) {
	if value != nil && *value != "" {
		*field = *value
	}
}

// label is what the phone calls a tool: the agent's title for this call,
// else its tool name, else its kind. An edit whose title climbs out of the
// folder ("File ../../tmp/a.txt", as Antigravity writes them) is named by the
// file it changes instead.
func (st *toolState) label(workdir string) string {
	if st.kind == "edit" && st.path != "" && strings.Contains(st.title, "..") {
		path := st.path
		if rel, err := filepath.Rel(workdir, path); err == nil && !strings.HasPrefix(rel, "..") {
			path = rel
		}
		return "Edit " + path
	}
	for _, s := range []string{st.title, st.name, st.kind} {
		if s != "" {
			return s
		}
	}
	return "tool"
}

// permission asks the phone whether a tool may run, with the agent's own
// options; false when the turn ended first or the answer isn't one of them.
func (t *turnState) permission(ctx context.Context, p permissionParams) (string, bool) {
	t.mu.Lock()
	t.tool(p.ToolCall)
	st := t.tools[p.ToolCall.ToolCallID]
	approval := agent.Approval{CallID: p.ToolCall.ToolCallID, Title: st.label(t.workdir), Kind: st.kind, Input: st.call.Input}
	if t.read != nil {
		if tool, ok := t.read(st.call); ok {
			approval.Title, approval.Input = toollabel.Asked(tool.Name, tool.Args, tool.Label), tool.askedInput(st.call.Input)
		}
	}
	name := st.name
	t.mu.Unlock()
	if t.allows != nil && t.allows(name) {
		// Once where the agent offers it: grok lists "don't ask again" first and
		// keeps that for the project, past the turn's permission mode.
		for _, kind := range []string{"allow_once", "allow"} {
			for _, o := range p.Options {
				if strings.HasPrefix(o.Kind, kind) {
					return o.OptionID, true
				}
			}
		}
	}
	if approval.Kind == "" {
		approval.Kind = "other"
	}
	approval.Options = approvalOptions(p.Options)
	if t.io.Ask == nil {
		return "", false
	}
	answer, err := t.io.Ask(ctx, approval)
	if err != nil {
		return "", false
	}
	var picked string
	if json.Unmarshal(answer, &picked) != nil {
		return "", false
	}
	ok := slices.ContainsFunc(p.Options, func(o permissionOption) bool { return o.OptionID == picked })
	return picked, ok
}

// approvalOptions is what an agent offers as every agent's approval reads: the
// one-time yes first and refusals last, those two named plainly. A lasting
// answer keeps the agent's words, which say what it covers.
func approvalOptions(offered []permissionOption) []agent.ApprovalOption {
	plain := map[string]string{"allow_once": "Yes", "reject_once": "No"}
	count := map[string]int{}
	for _, o := range offered {
		count[o.Kind]++
	}
	options := make([]agent.ApprovalOption, len(offered))
	for i, o := range offered {
		options[i] = agent.ApprovalOption{OptionID: o.OptionID, Name: o.Name, Kind: o.Kind}
		if name, ok := plain[o.Kind]; ok && count[o.Kind] == 1 {
			options[i].Name = name
		}
	}
	rank := func(o agent.ApprovalOption) int {
		switch {
		case o.Kind == "allow_once":
			return 0
		case strings.HasPrefix(o.Kind, "allow"):
			return 1
		case o.Kind == "reject_once":
			return 2
		default:
			return 3
		}
	}
	slices.SortStableFunc(options, func(a, b agent.ApprovalOption) int { return rank(a) - rank(b) })
	return options
}

// waitingTool is the newest tool call shown and not yet finished; "" when
// none is.
func (t *turnState) waitingTool() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	var newest string
	for _, id := range t.order {
		if st := t.tools[id]; st.announced && !st.done {
			newest = id
		}
	}
	return newest
}

// record shows an event live and keeps it in the transcript.
func (t *turnState) record(e agent.Event) {
	t.io.Emit(e)
	t.write(e)
}

// write keeps an event in the transcript under its turn; a failed write
// loses that line of history, not the turn.
func (t *turnState) write(e agent.Event) {
	e.TurnID = t.io.TurnID
	_ = t.file.event(e)
}

func (t *turnState) flushText() {
	if t.text.Len() > 0 {
		t.write(agent.Event{Kind: agent.EventText, Text: t.text.String()})
		t.text.Reset()
	}
}

func (t *turnState) flushReasoning(kind agent.EventKind) {
	if t.reasoning.Len() > 0 {
		t.write(agent.Event{Kind: kind, Text: t.reasoning.String()})
		t.reasoning.Reset()
	}
}

// holding reports that thoughts wait for a call the apps show.
func (t *turnState) holding() bool { return t.shows != nil && !t.hasTool }

// endRun ends a run of thoughts and calls, at text, a prompt or the turn's
// end. Thoughts still held had no call beside them.
func (t *turnState) endRun() {
	kind := agent.EventReasoning
	if t.holding() {
		kind = agent.EventThought
	}
	t.flushReasoning(kind)
	t.hasTool = false
}

// finish writes what is still buffered once the prompt has its answer, after
// the results still waiting on the agent's record.
func (t *turnState) finish() {
	t.fills.Wait()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.endRun()
	t.flushText()
}

// name keeps the agent's title for its chat when the chat has none yet, so
// it is named as Claude's and Codex's are, and a rename stays the user's.
func (t *turnState) name(title string) {
	title = strings.TrimSpace(title)
	if title == "" {
		return
	}
	if info, err := readInfo(t.file.path); err == nil && info.Title == "" {
		_ = t.file.append(line{Type: lineTitle, Title: title})
	}
}

// count adds a prompt's tokens to the turn's.
func (t *turnState) count(r promptResult) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.usageIn != nil && len(r.Meta) > 0 {
		u := t.usageIn(r.Meta)
		t.usage.InputTokens += u.InputTokens
		t.usage.OutputTokens += u.OutputTokens
		t.usage.CacheReadTokens += u.CacheReadTokens
		t.usage.CacheCreationTokens += u.CacheCreationTokens
		t.usage.CostUSD += u.CostUSD
		if u.ContextUsed > 0 {
			t.usage.ContextUsed, t.usage.ContextSize = u.ContextUsed, u.ContextSize
		}
	}
	u := r.Usage
	if u == nil {
		return
	}
	t.usage.InputTokens += u.InputTokens
	t.usage.OutputTokens += u.OutputTokens
	t.usage.CacheReadTokens += u.CachedReadTokens
	t.usage.CacheCreationTokens += u.CachedWriteTokens
}

func (t *turnState) result(stopReason string) agent.Result {
	t.mu.Lock()
	defer t.mu.Unlock()
	usage := t.usage
	return agent.Result{StopReason: stopReason, Usage: &usage}
}

// blockText is a content block's text; other kinds have none to show.
func blockText(raw json.RawMessage) string {
	var b contentBlock
	if json.Unmarshal(raw, &b) != nil || b.Type != "text" {
		return ""
	}
	return b.Text
}

// toolOutput is a finished call's text, its diffs, or else its raw output.
func toolOutput(u update) string {
	var items []toolContent
	_ = json.Unmarshal(u.Content, &items)
	var parts []string
	for _, item := range items {
		switch item.Type {
		case "content":
			if item.Content.Type == "text" && item.Content.Text != "" {
				parts = append(parts, item.Content.Text)
			}
		case "diff":
			parts = append(parts, item.Path+"\n"+item.NewText)
		}
	}
	out := strings.Join(parts, "\n")
	if out == "" && present(u.RawOutput) {
		var s string
		if json.Unmarshal(u.RawOutput, &s) == nil {
			out = s
		} else {
			out = string(u.RawOutput)
		}
	}
	return capOutput(out)
}

// capOutput is a result cut to what the transcript keeps.
func capOutput(out string) string {
	if len(out) > toolOutputLimit {
		out = out[:toolOutputLimit]
	}
	return out
}

func present(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null"
}
