package chatlive

import (
	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatwire"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/store"
)

// Every event the chats family emits, in one place. The client declares the
// same set under the same names in ChatEvents.swift; the emit catalog test
// holds the two together.

func init() {
	emit.Register(Appended{}, Tool{}, Subagents{}, Streaming{}, Approval{}, Changed{}, Removed{}, Attention{})
}

// chatRoom is the room for one chat's watchers.
func chatRoom(id store.ChatID) emit.Room { return emit.Room("chat:" + string(id)) }

// Appended is new transcript rows from a device's cursor on, per device, in
// a chats.messages reply's shape so a push and a fetched page share one
// client path.
type Appended struct {
	chatwire.Page
}

func (Appended) Method() string { return "chats.appended" }

// Tool is one call a device's open tool sheet shows, sent whole each time a
// row of it lands, so a running command's sheet fills in without a refetch.
type Tool struct {
	ChatID string `json:"chat_id"`
	chatwire.ToolDetail
}

func (Tool) Method() string { return "chats.tool" }

// Subagents is where each call's agents stand, sent to a device watching the
// chat as it subscribes and whenever one writes: a workflow's row counts its
// agents from it, and an open subagent or workflow page reads again.
type Subagents struct {
	ChatID string         `json:"chat_id"`
	Calls  []SubagentCall `json:"calls" wire:"array"`
}

func (Subagents) Method() string { return "chats.subagents" }

// SubagentCall is the agents one call started: how many, and how many the
// run has a result for. Revision moves whenever any of them changes.
type SubagentCall struct {
	CallID   string `json:"call_id"`
	Agents   int    `json:"agents"`
	Done     int    `json:"done"`
	Revision int64  `json:"revision"`
}

// Streaming is the whole text of an in-flight turn so far, not the piece
// since last time, so duplicates and missed pushes self-heal. The last one
// is the room's state until the turn is done.
type Streaming struct {
	ChatID string `json:"chat_id"`
	TurnID string `json:"turn_id"`
	Text   string `json:"text"`

	// The message the turn answers, on whole snapshots only: a watcher can
	// show it before the agent's own transcript records it, seconds later.
	Prompt      string             `json:"prompt,omitempty"`
	Attachments []agent.Attachment `json:"attachments,omitempty"`

	// Offset is where Text goes in the turn's text, in bytes, on a push that
	// carries only what was added; without it, Text is the whole of it.
	Offset *int `json:"offset,omitempty"`

	// The turn is over. The client keeps showing this text until the real,
	// indexed event arrives on the append lane, so the message does not blink
	// out and back in as it settles.
	Done bool `json:"done"`

	streamTiming
	emit.Stamp

	// delta sends Text from `from` on (emit.Delta); the room keeps it whole.
	delta bool
	from  int
}

func (Streaming) Method() string { return "chats.streaming" }

// Delta is the push: what the text gained since the last one, or all of it.
func (s Streaming) Delta() emit.Event {
	if !s.delta {
		return s
	}
	from := s.from
	s.Text, s.Offset, s.Prompt, s.Attachments = s.Text[from:], &from, "", nil
	return s
}
func (Streaming) StateKey() string { return "streaming" }
func (s Streaming) Retain() bool   { return !s.Done }
func (s Streaming) Stamped(st emit.Stamp) emit.Stateful {
	s.Stamp = st
	return s
}

// Approval is the prompt a turn is blocked on: its own method, since ignoring
// it leaves the agent blocked. A nil approval withdraws it, answered here or
// elsewhere.
type Approval struct {
	ChatID   string          `json:"chat_id"`
	TurnID   string          `json:"turn_id"`
	Approval *agent.Approval `json:"approval"`
	emit.Stamp
}

func (Approval) Method() string   { return "chats.approval" }
func (Approval) StateKey() string { return "approval" }
func (a Approval) Retain() bool   { return a.Approval != nil }
func (a Approval) Stamped(st emit.Stamp) emit.Stateful {
	a.Stamp = st
	return a
}

// Live is the chats.subscribe reply: the turn streaming and the prompt it is
// blocked on, null when none, so a returning device clears what ended while
// it was away. Pushes at or below Revision are already reflected.
type Live struct {
	emit.Stamp
	Streaming *Streaming `json:"streaming"`
	Approval  *Approval  `json:"approval"`

	// What an Open adds, absent otherwise and from a host older than
	// subscribe_cursor: Page, the rows the device lacks, read after joining;
	// Reset, that its cursor no longer held (another cache or generation, or
	// past the end), so Page is the newest rows; Chat, its chats.info row.
	Page  *chatwire.Page `json:"page,omitempty"`
	Reset bool           `json:"reset,omitempty"`
	Chat  *store.Chat    `json:"chat,omitempty"`
}

// Changed is one chat's list row after it moved: a sweep found new activity,
// it was resolved, a send landed in it. Sent to every paired device, since a
// list is open on any of them; same shape as a chats.list row.
type Changed struct {
	store.Chat
}

func (Changed) Method() string { return "chats.changed" }

// Removed is a chat the user deleted, transcript and all. Sent to every
// paired device so lists and an open transcript let go of it.
type Removed struct {
	ChatID string `json:"chat_id"`
}

func (Removed) Method() string { return "chats.removed" }

// Attention kinds: a turn is blocked on the user, was unblocked, or ended, or
// its agent messaged the user as it works on (AttentionMessage, which only the
// host's own alert hears: the apps know the other five).
const (
	AttentionApproval = "approval"
	AttentionResolved = "resolved"
	AttentionFinished = "finished"
	AttentionFailed   = "failed"
	AttentionStopped  = "stopped"
	AttentionMessage  = "message"
)

// Attention is something about a chat that wants the user, sent to every
// paired device rather than the chat's room, so the voice agent can say and
// answer it whichever chat is open. A question is an approval with questions.
type Attention struct {
	ChatID   string          `json:"chat_id"`
	TurnID   string          `json:"turn_id"`
	Kind     string          `json:"kind"`
	Approval *agent.Approval `json:"approval,omitempty"`
	// The call a resolved approval answered.
	CallID string `json:"call_id,omitempty"`
	Error  string `json:"error,omitempty"`
	// The turn's summary: turnsummary.Text of its final message, or all the
	// prose of the one an AttentionMessage is about.
	Summary string `json:"summary,omitempty"`
	// False for a turn in the user's terminal: turns.respond cannot reach it.
	// An ended turn that is answerable gets the chat's composer in the phone's alert.
	Answerable bool `json:"answerable"`
	// Viewed is whether the user is looking at the chat on a device
	// (chats.viewing), or its turn ended for the chat that started it
	// (parent_id): a turn's end then alerts nowhere else.
	Viewed bool `json:"viewed,omitempty"`
	// Final is an ended turn's last message as the agent wrote it, for the
	// host's own alert; phones get Summary.
	Final string `json:"-"`
}

func (Attention) Method() string { return "chats.attention" }

// Ended is whether a turn is over, rather than waiting or unblocked.
func (a Attention) Ended() bool {
	return a.Kind == AttentionFinished || a.Kind == AttentionFailed || a.Kind == AttentionStopped
}
