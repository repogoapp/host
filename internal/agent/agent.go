// Package agent runs turns over any Adapter and normalizes what they emit, and
// holds the shared CLI mechanics (install, update, sign-in, one-shots) that
// each provider in internal/agents configures.
package agent

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/device"
)

// Kind names a Provider; the constants live beside each provider's entry.
type Kind string

// ChatID is how a chat is named everywhere: "<agent>:<session_id>".
func ChatID(kind Kind, sessionID string) string { return string(kind) + ":" + sessionID }

// SplitChatID undoes ChatID; ok is false unless both halves are present.
func SplitChatID(id string) (kind Kind, sessionID string, ok bool) {
	k, sessionID, ok := strings.Cut(id, ":")
	return Kind(k), sessionID, ok && k != "" && sessionID != ""
}

// PermissionMode is how aggressively an agent may act without asking. Each
// adapter maps it onto its own CLI's vocabulary; the names here are the
// product's, not any provider's.
type PermissionMode string

const (
	PermissionApprovalRequired PermissionMode = "approval-required"
	PermissionAutoAcceptEdits  PermissionMode = "auto-accept-edits"
	PermissionFullAccess       PermissionMode = "full-access"
)

// TurnConfig is the flat per-turn knob set. Empty means "use the agent's
// default" — never a zero value the adapter has to guess about.
type TurnConfig struct {
	PermissionMode PermissionMode `json:"permission_mode,omitempty"`

	// agent | plan. Claude maps plan onto its own permission mode.
	Mode string `json:"mode,omitempty"`

	Model string `json:"model,omitempty"`

	// low | medium | high | xhigh | max. Claude passes it as --effort; Codex as
	// a model_reasoning_effort config override.
	ReasoningLevel string `json:"reasoning_level,omitempty"`

	// Claude only, as --autocompact: "auto" or a token count.
	ContextWindow string `json:"context_window,omitempty"`

	// Faster output for more quota, on the models that offer it. Both bridges
	// expose it as an on/off option; a model without it ignores it.
	FastMode bool `json:"fast_mode,omitempty"`

	// KeepModel is set by the host for an agent's send that names no model:
	// it keeps the model the chat last ran. Without it, no model is the
	// agent's default, which the app sends when the user picks it.
	KeepModel bool `json:"-"`
}

// Handoff is private to a single provider send. Report takes only fixed
// stage names, never transcript text or a provider's error payload.
type Handoff struct {
	Text   string
	Lookup string
	// Rebuild is needed only if an adapter cannot load its own history.
	Rebuild func() string
	Report  func(method, outcome string)
}

// A process can lack the built-in server even in a project that allows it.
// Only advertise a tool the arriving session actually has.
func (req *TurnRequest) SelectHandoff(tools Tools, attached bool) {
	h := req.Handoff
	if h == nil || h.Lookup == "" {
		return
	}
	if attached && req.App == "" && tools != nil && tools.On(req.Cwd) {
		h.Text = h.Lookup
		h.Observe("context", "lookup")
	} else {
		h.Observe("context", "inline")
		if h.Text == "" && h.Rebuild == nil {
			req.Handoff = nil
		}
	}
	h.Lookup = ""
}

// Take is called once by the adapter when forming the provider input.
// Release the transcript slices before waiting for the answer.
func (h *Handoff) Take(replay bool) string {
	rebuild := h.Rebuild
	h.Rebuild = nil
	if replay && rebuild != nil {
		return rebuild()
	}
	return h.Text
}

func (h *Handoff) Observe(method, outcome string) {
	if h != nil && h.Report != nil {
		h.Report(method, outcome)
	}
}

type TurnRequest struct {
	Handoff *Handoff `json:"-"`

	// Serializes turns. Two sends against the same ChatID queue; different
	// chats run concurrently.
	ChatID string `json:"chat_id"`

	Cwd    string     `json:"cwd"`
	Agent  Kind       `json:"agent"`
	Prompt string     `json:"prompt"`
	Config TurnConfig `json:"config,omitempty"`

	// Title names a new chat; the device writes it from the first prompt.
	// Empty leaves the chat to the prompt's opening words.
	Title string `json:"title,omitempty"`

	// Provider-side conversation to continue. Empty starts fresh. This is the
	// provider's own id, not ours — we do not reimplement conversation state
	// the CLI already keeps.
	SessionID string `json:"session_id,omitempty"`

	// Files sent with the prompt, already on this host's disk. A prompt may
	// be nothing but attachments: a screenshot is a whole question.
	Attachments []Attachment `json:"attachments,omitempty"`

	// Device sent the turn, taken from its connection and never from params:
	// RepoGo's browser tool drives the preview on that phone.
	Device device.ID `json:"-"`

	// Parent is the chat whose agent started this one, from the calling
	// session or the chat's marks and never from params. A child's own tools
	// can't start or message chats.
	Parent string `json:"parent,omitempty"`

	// App is the outside app (Connected Apps) that sent this turn, from the
	// caller and never from params: the turn's tools are that app's grant. A
	// user's turn has none. Kept on a queued turn, so a restart can't drop it.
	App string `json:"app,omitempty"`

	// Picked is set when the sender chose Agent. A queued turn that didn't
	// follows its chat to whichever agent has it by then.
	Picked bool `json:"picked,omitempty"`
}

// Attachment is one file that came with a prompt. The bytes are read back
// from Path when the turn runs, so the request stays small enough to report.
type Attachment struct {
	Name     string `json:"name"`
	MimeType string `json:"mime_type"`
	Path     string `json:"path"`
}

func (a Attachment) IsImage() bool { return strings.HasPrefix(a.MimeType, "image/") }

type EventKind string

const (
	EventTurnStarted EventKind = "turn_started"

	// What the user said. Absent from a turn we start (the caller already has
	// the prompt) but present throughout a transcript we read back, which is
	// what lets one Event type describe both.
	EventUserMessage EventKind = "user_message"

	// The agent began a turn no one prompted: a background task reporting
	// back, a peer or a coordinator. Text is the origin ("task-notification").
	// Never drawn as a message; it starts a reply the way a prompt does.
	EventAgentTurn EventKind = "agent_turn"

	// Something RepoGo did to the chat, such as forking it. Never from a
	// transcript: the store adds these rows (store.ChatEvent).
	EventChatEvent EventKind = "chat_event"

	EventText      EventKind = "text"
	EventReasoning EventKind = "reasoning"
	// A thought with no tool call beside it, from an agent that thinks before
	// every reply (grok): the apps keep it in the turn's work row, not as a
	// row of its own. Live, it is an EventReasoning like any other.
	EventThought    EventKind = "thought"
	EventToolCall   EventKind = "tool_call"
	EventToolResult EventKind = "tool_result"
	// The agent messaged the user while it works on, waiting for no answer.
	// Live only: a transcript has the tool call that sent it.
	EventMessage      EventKind = "message"
	EventTurnFinished EventKind = "turn_finished"
	EventTurnFailed   EventKind = "turn_failed"

	// The agent is blocked until someone answers. This is the state that is
	// invisible on disk, so only a live protocol client can report it.
	EventApprovalRequested EventKind = "approval_requested"
	EventApprovalResolved  EventKind = "approval_resolved"
)

// Approval is an agent blocked on a person: permission to act, answered with
// one of Options (the agent's own, echoed back verbatim), or Questions,
// answered per question.
type Approval struct {
	CallID    string           `json:"call_id"`
	Title     string           `json:"title"`
	Kind      string           `json:"kind"`
	Input     json.RawMessage  `json:"input,omitempty"`
	Options   []ApprovalOption `json:"options,omitempty"`
	Questions []Question       `json:"questions,omitempty"`
}

// Question is one field of an agent's form. The answer is keyed by ID and is
// an option label, or labels when MultiSelect; free text goes under CustomID.
type Question struct {
	ID          string           `json:"id"`
	CustomID    string           `json:"custom_id,omitempty"`
	Header      string           `json:"header,omitempty"`
	Text        string           `json:"text"`
	MultiSelect bool             `json:"multi_select,omitempty"`
	Options     []QuestionOption `json:"options"`
}

type QuestionOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// ApprovalQuestion is the Kind of an approval that is a form to fill in.
const ApprovalQuestion = "question"

type ApprovalOption struct {
	OptionID string `json:"option_id"`
	Name     string `json:"name"`
	Kind     string `json:"kind"`
}

type ToolCall struct {
	CallID  string          `json:"call_id,omitempty"`
	Name    string          `json:"name"`
	Input   json.RawMessage `json:"input,omitempty"`
	Output  string          `json:"output,omitempty"`
	IsError bool            `json:"is_error,omitempty"`

	// Result is what the agent recorded about the run beyond its text; nil
	// when it recorded nothing a tool page draws.
	Result *ToolResult `json:"result,omitempty"`
}

// ToolResult is a call's outcome as the agent stored it. Each field is set
// only when the agent recorded it; ExitCode is a pointer because 0 is a result.
type ToolResult struct {
	ExitCode    *int          `json:"exit_code,omitempty"`
	DurationMS  int64         `json:"duration_ms,omitempty"`
	Interrupted bool          `json:"interrupted,omitempty"`
	TimedOut    bool          `json:"timed_out,omitempty"`
	Stderr      string        `json:"stderr,omitempty"`
	Commands    []ToolCommand `json:"commands,omitempty"`
	Created     bool          `json:"created,omitempty"`
	URLs        []ToolURL     `json:"urls,omitempty"`
	HTTPStatus  int           `json:"http_status,omitempty"`
	// Answers is each question's answer by its text, as the user gave it.
	Answers map[string]string `json:"answers,omitempty"`
	// Tokens and ToolUses are what a subagent spent on its report.
	Tokens   int64 `json:"tokens,omitempty"`
	ToolUses int   `json:"tool_uses,omitempty"`
}

// ToolCommand is one command a Codex code cell ran.
type ToolCommand struct {
	Command    string `json:"command,omitempty"`
	ExitCode   *int   `json:"exit_code,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	Output     string `json:"output,omitempty"`
}

// ToolURL is one page a web search returned.
type ToolURL struct {
	Title string `json:"title,omitempty"`
	URL   string `json:"url,omitempty"`
}

type Usage struct {
	InputTokens         int64   `json:"input_tokens"`
	OutputTokens        int64   `json:"output_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheCreationTokens int64   `json:"cache_creation_tokens"`
	CostUSD             float64 `json:"cost_usd"`
	DurationMS          int64   `json:"duration_ms"`

	// ContextUsed is how full the window was for this turn's last request and
	// ContextSize the window itself; zero is unknown. A window, not a total, so not
	// derived from the token counts; not persisted, the transcript is durable.
	ContextUsed int64 `json:"context_used,omitempty"`
	ContextSize int64 `json:"context_size,omitempty"`
}

// Event is the normalized unit. Seq is monotonic within a turn and is assigned
// by the Manager, not by adapters — an adapter that counted its own would drift
// the moment it emitted from more than one place.
type Event struct {
	TurnID string    `json:"turn_id"`
	Seq    uint64    `json:"seq"`
	Kind   EventKind `json:"kind"`

	// When it happened, Unix milliseconds. Stamped by the Manager on a live
	// turn and by the parser from the transcript line on a read-back, so a
	// client can time a turn either way. Zero is unknown.
	At int64 `json:"at,omitempty"`

	// Deltas for EventText and EventReasoning. Consumers append; they are never
	// cumulative.
	Text string `json:"text,omitempty"`

	Tool *ToolCall `json:"tool,omitempty"`

	// Set on EventTurnStarted and EventTurnFinished so a caller can resume this
	// conversation later without tracking it separately.
	SessionID string `json:"session_id,omitempty"`

	// Set on EventApprovalRequested.
	Approval *Approval `json:"approval,omitempty"`

	Usage *Usage `json:"usage,omitempty"`
	Error string `json:"error,omitempty"`

	// Another app will answer the prompt, so this finish must not alert.
	HandedOff bool `json:"-"`
}

// StopHandedOff is the Result.StopReason of a turn whose prompt another app
// holding the chat accepted.
const StopHandedOff = "queued"

// TurnIO is what an adapter is given to talk to the outside world. Ask is
// separate from Emit because it blocks, which is what a permission prompt needs.
type TurnIO struct {
	Emit func(Event)

	// Activity keeps a turn alive while the provider owns background work.
	Activity func(busy bool)

	// Report the session before questions, transcript events or prompt dispatch.
	// An error stops the send. A later report may supply the model.
	Session func(sessionID, model string) error

	// A locally owned turn cannot be forwarded to an external writer.
	RequireLocal bool

	// Ask blocks until the user answers or ctx ends: a JSON string naming the
	// option, or an object of answers for a form. Returning an error declines.
	Ask func(context.Context, Approval) (json.RawMessage, error)

	// The turn and who sent it, for RepoGo's own tools.
	TurnID string
	Device device.ID
	// What the turn runs with and the chat that started its chat, the limits
	// on what RepoGo's tools let it start or message.
	Config TurnConfig
	Parent string
	// App is the outside app that sent the turn; its tools are that app's grant.
	App string

	// Read is told a message Steer took is with the agent, by the id it was
	// steered under: until then it can still be taken back or run as a turn.
	Read func(id string)
}

// ReportRead is a steered message reaching the agent.
func (io TurnIO) ReportRead(id string) {
	if io.Read != nil {
		io.Read(id)
	}
}

// ReportSession lets a caller reject the session before any prompt is sent.
func (io TurnIO) ReportSession(id, model string) error {
	if io.Session == nil {
		return nil
	}
	return io.Session(id, model)
}

// Adapter is one coding agent. Implementations own their CLI's protocol and
// nothing else — no queueing, no sequencing, no fan-out.
type Adapter interface {
	Kind() Kind

	// Available reports whether this agent can run here: binary present and
	// logged in. Checked before a turn is accepted so a caller gets a clear
	// error instead of a failed turn.
	Available() error

	// Send calls io.ReportSession before asking or sending, and stops on
	// error. It emits each event through io.Emit until done or cancelled.
	// The Manager owns EventTurnStarted/Finished/Failed.
	Send(ctx context.Context, req TurnRequest, io TurnIO) (Result, error)
}

// Delegator is an Adapter that knows whether a chat's process still runs
// agents of its own, which can go on after the turn that started them.
type Delegator interface {
	Delegating(chatID string) bool
}

// Steerer is an Adapter that adds input to its running turn turnID, read
// before the model's next request, and never cuts off what the agent is doing.
// It reports id through the turn's TurnIO.Read once the agent has it, which
// can be before Steer returns or never. An error means it was not added.
type Steerer interface {
	Steer(ctx context.Context, turnID, id string, req TurnRequest) error
}

// Unsteerer is a Steerer that can take back a message the agent hasn't read;
// false means it can't any more.
type Unsteerer interface {
	Unsteer(ctx context.Context, chatID, id string) bool
}

// Joiner is an Adapter whose process for a chat can start a turn by itself,
// such as a reply to a finished background task. It calls adopt when one
// starts; Join then runs that turn as Send runs one it was given.
type Joiner interface {
	OwnTurns(adopt func(chatID, cwd string))
	Join(ctx context.Context, chatID string, io TurnIO) (Result, error)
}

// Result is what an adapter learned about the turn as a whole.
type Result struct {
	SessionID  string
	StopReason string
	Usage      *Usage
}

// UnixMillis is an RFC 3339 timestamp, as every provider writes them, in unix
// milliseconds; 0 when empty or unreadable, which clients read as unknown.
func UnixMillis(s string) int64 {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}
