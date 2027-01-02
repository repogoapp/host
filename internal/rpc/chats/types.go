package chats

import (
	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chat"
	"github.com/repogoapp/host/internal/chatwire"
	gitcore "github.com/repogoapp/host/internal/git"
	"github.com/repogoapp/host/internal/store"
)

type ChatParams struct {
	ChatID store.ChatID `json:"chat_id" doc:"The chat's id, as chats.list gives it"`
}

// Query is one reading of the inbox: the same keys for the list and for a
// chat's neighbours in it, so the arrows step through exactly the rows shown.
type Query struct {
	// Cwd scopes the list to one project; Cwds narrows it to a set. Empty is
	// every chat on this host.
	Cwd  string   `json:"cwd" doc:"A project's folder; empty is every project"`
	Cwds []string `json:"cwds" doc:"Several projects' folders"`

	// Resolved: true is the done pile, false the live list, null both.
	Resolved *bool `json:"resolved" doc:"true: only resolved chats; false: only open ones; omit for both"`

	// Agent narrows to one agent's chats ("claude", "codex"); empty is all.
	Agent string `json:"agent" doc:"Only this agent's chats: claude, codex; empty is all"`

	// Sort: "activity" (default), "created" or "title". Order: "desc" (default) or "asc".
	Sort  string `json:"sort" doc:"activity (default), created or title"`
	Order string `json:"order" doc:"desc (default) or asc"`

	// Search keeps the chats whose title, prompts and replies hold every word
	// of it; each row carries match and search_rank. Search overrides Sort and
	// Order with relevance then descending activity.
	Search string `json:"search" doc:"Words a chat's title, prompts or replies must all hold"`

	// Parent lists the chats one chat's agent started; empty leaves them out
	// unless Search is set, as the drawer does.
	Parent store.ChatID `json:"parent" doc:"Only the chats this chat's agent started; empty leaves those out"`
}

func (q Query) store() store.ChatQuery {
	return store.ChatQuery{
		Cwd: q.Cwd, Cwds: q.Cwds, Resolved: q.Resolved, Agent: q.Agent, Search: q.Search, Parent: q.Parent,
		Sort: store.ChatSort(q.Sort), Order: store.ChatOrder(q.Order),
	}
}

type ListParams struct {
	Query
	Limit   int  `json:"limit" doc:"Chats per page"`
	Refresh bool `json:"refresh" doc:"Re-read the agents' files first; slow, leave false"`

	// Cursor is the previous reply's next_cursor; empty starts over.
	Cursor string `json:"cursor" doc:"The previous page's next_cursor; empty starts over"`
}

type ListResult struct {
	Chats      []store.Chat `json:"chats" wire:"array"`
	NextCursor string       `json:"next_cursor"`
}

type MessagesParams struct {
	ChatID     store.ChatID `json:"chat_id" doc:"The chat's id, as chats.list gives it"`
	SinceIndex int          `json:"since_index" doc:"Messages after this index"`
	Limit      int          `json:"limit" doc:"Messages per page"`

	// A transcript opens at the bottom and pages upward, so the two directions
	// need separate cursors. Absent both, this is the live push cursor's read.
	Tail        bool `json:"tail" doc:"Read the newest messages"`
	BeforeIndex *int `json:"before_index" doc:"Messages before this index, to page older"`
}

// OutlineResult is every prompt in the chat, oldest first, and the generation
// their indexes were read from.
type OutlineResult struct {
	Prompts    []store.OutlinePrompt `json:"prompts" wire:"array"`
	Generation int64                 `json:"generation"`
}

// AttachmentsParams asks for one page of a chat's files.
type AttachmentsParams struct {
	ChatID store.ChatID `json:"chat_id"`
	// From is "user" for files sent, "agent" for what replies show, "" for both.
	From store.AttachmentFrom `json:"from,omitempty"`
	// Before is the last page's next; 0 or absent starts at the newest.
	Before int `json:"before,omitempty"`
	// Limit is 30 when absent, at most 100; one message's files may run past it.
	Limit int `json:"limit,omitempty"`
}

// AttachmentsResult is one page of the files sent in the chat and the images
// and videos its replies show that are still there, newest message first, and
// the generation their indexes were read from.
type AttachmentsResult struct {
	Attachments []store.ChatAttachment `json:"attachments" wire:"array"`
	// Total counts every page's files.
	Total int `json:"total"`
	// Next is the following page's before, absent at the end.
	Next       int   `json:"next,omitempty"`
	Generation int64 `json:"generation"`
}

type ToolsSubscribeParams struct {
	ChatID  store.ChatID `json:"chat_id"`
	CallIDs []string     `json:"call_ids" wire:"array"`
}

type ToolsSubscribeResult struct {
	Tools []chatwire.ToolDetail `json:"tools" wire:"array"`
}

type ToolsUnsubscribeParams struct {
	ChatID  store.ChatID `json:"chat_id"`
	CallIDs []string     `json:"call_ids" wire:"array"`
}

type SubagentParams struct {
	ChatID store.ChatID `json:"chat_id"`
	CallID string       `json:"call_id"`
	// AgentID names an agent of the workflow CallID started; such an agent
	// has no call of its own.
	AgentID string `json:"agent_id,omitempty"`
}

type WorkflowParams struct {
	ChatID store.ChatID `json:"chat_id"`
	CallID string       `json:"call_id"`
}

// WorkflowResult is a Workflow call's agents in the order its run started them.
type WorkflowResult struct {
	Agents []WorkflowAgent `json:"agents" wire:"array"`
}

// WorkflowAgent is one agent of a workflow run, as its row draws it.
type WorkflowAgent struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Phase string `json:"phase"`
	// Done is set once the run recorded the agent's result.
	Done bool `json:"done"`
	// StartedAt and UpdatedAt are Unix milliseconds: its transcript's first
	// line, and its last write.
	StartedAt int64 `json:"started_at"`
	UpdatedAt int64 `json:"updated_at"`
	// Result is the agent's answer, cut short for the row.
	Result string `json:"result"`
}

// SubagentResult is a subagent's steps: its type and name for the page's
// header, and its rows in chats.messages' shape.
type SubagentResult struct {
	Kind   string             `json:"kind"`
	Name   string             `json:"name"`
	Events []chatwire.Message `json:"events" wire:"array"`
	// Tools is every step's call whole: a subagent's page is itself a sheet.
	Tools []chatwire.ToolDetail `json:"tools" wire:"array"`
}

type SendParams struct {
	ChatID store.ChatID `json:"chat_id" doc:"The chat's id, as chats.list gives it"`
	Turn   chat.Turn    `json:"turn" doc:"The message"`
	// Steer adds the turn to the chat's running one where the agent allows it.
	Steer bool `json:"steer" doc:"Add it to the running turn instead of queueing it"`
	// IdempotencyKey names this send, so a repeat after a lost reply runs it
	// once. Only a device's counts; agents never see it.
	IdempotencyKey string     `json:"idempotency_key,omitempty" doc:"The sender's key for this send; a repeat with it within a day gets the first answer"`
	Agent          agent.Kind `json:"agent,omitempty" doc:"The agent to answer from now on, as agents.list names it. A new chat needs one; omit it to continue a chat with the agent it's on"`
	AgentPosition  *int       `json:"agent_position,omitempty" doc:"Optional last seen handoff position, zero before the first switch"`
	// Fork sends the turn into a copy of the chat, made as it stands, and
	// leaves this one and its running turn alone. An agent picked switches
	// the copy. A device forks, or an agent here, which may fork its own chat.
	Fork bool `json:"fork,omitempty" doc:"Send it into a new copy of the chat instead, leaving this one as it is. A chat can fork itself"`
	// ForkAfterTurn ends the copy at that turn's last row, as a message names
	// its turn; without it the copy has the whole chat. A device's fork
	// with an empty turn sends nothing: the copy waits for its first message.
	ForkAfterTurn string `json:"fork_after_turn,omitempty" doc:"With fork: the last turn the copy keeps, as the chat's messages name it. Omit it to copy the whole chat"`
	// ForkCwd is the project the copy runs in. Files aren't copied there.
	ForkCwd string `json:"fork_cwd,omitempty" doc:"With fork: the project folder the copy runs in, such as another worktree. Files the chat changed aren't copied there. Omit it to stay in the chat's own folder"`
	// Target is ChatID, or the project of a new chat.
	Target *SendTarget `json:"target,omitempty" doc:"Where the message goes: exactly one of chat_id, for a chat there is, or cwd, for a new one"`
}

// SendTarget is a chat there is, or where to start one.
type SendTarget struct {
	ChatID store.ChatID `json:"chat_id,omitempty" doc:"An existing chat's id, as chats.list gives it"`
	Cwd    string       `json:"cwd,omitempty" doc:"Start a new chat in this project folder; it needs agent"`
	Title  string       `json:"title,omitempty" doc:"With cwd: the new chat's name; empty has its agent name it"`
	Child  *bool        `json:"child,omitempty" doc:"With cwd: false opens a normal chat for the user; omit to start one under this chat"`
}

type SendResult struct {
	TurnID string          `json:"turn_id"`
	State  agent.TurnState `json:"state"`
	// Steered means the running turn TurnID has read it. Otherwise TurnID is its
	// own, started or queued: chats.queue says when it waits to be read.
	Steered bool `json:"steered"`
	// ChatID is the copy a fork made. SendError is why the message didn't go
	// into it: the copy exists, so a client sends to it again rather than
	// forking twice, and TurnID and State are then empty.
	ChatID    store.ChatID `json:"chat_id,omitempty"`
	SendError string       `json:"send_error,omitempty"`
	// Agent is who answers; ModelLabel is the model a new chat runs on.
	Agent      agent.Kind `json:"agent,omitempty"`
	ModelLabel string     `json:"model_label,omitempty"`
}

// StartParams starts a chat in the folder at Cwd, as chats.list filters by it. Title is the
// chat's name; empty has the chat's agent name it once it opens, showing the
// prompt's opening words until then.
type StartParams struct {
	Turn  chat.Turn `json:"turn" doc:"The first message"`
	Cwd   string    `json:"cwd" doc:"The project's folder"`
	Agent string    `json:"agent" doc:"The agent to run, as agents.list names it"`
	Title string    `json:"title" doc:"The chat's name; empty has its agent name it after the start"`
	// Child is for an agent starting a chat: unset or true starts one under
	// the calling chat, out of the drawer; false opens one for the user.
	Child *bool `json:"child,omitempty" doc:"For an agent: false opens a normal chat for the user; omit to start one under this chat"`
	// ParentID is for a plugin, whose start has no calling chat to go under.
	ParentID store.ChatID `json:"parent_id,omitempty" doc:"For a plugin: the chat to start this one under, out of the drawer; omit for a normal chat"`
	// Worktree is optional: without it the chat runs in Cwd. A failure to make
	// one starts nothing.
	Worktree gitcore.WorktreeStart `json:"worktree,omitempty" doc:"Run the chat in a new git worktree of the project, on a branch named after the title (two random words without one): local starts it from the branch's latest commit here, pushed or not; remote from its latest commit on the remote, fetched first; auto from the remote unless there are unpushed commits or no remote copy. Local edits stay behind unless worktree_changes is set. Omit it to run in the project's own folder"`
	// WorktreeBranch is the branch the sender was shown, so one switched here
	// meanwhile doesn't change the start.
	WorktreeBranch  string `json:"worktree_branch,omitempty" doc:"With worktree: the branch to start from, as git.branches names it; the one the project is on when left out"`
	WorktreeChanges bool   `json:"worktree_changes,omitempty" doc:"With worktree: copy uncommitted edits and non-ignored new files into the new folder"`
	// IdempotencyKey names this start, so a repeat after a lost reply starts
	// one chat. Only a device's counts; agents never see it.
	IdempotencyKey string `json:"idempotency_key,omitempty" doc:"The sender's key for this start; a repeat with it within a day gets the first answer"`
}

// StartResult is the new chat's turn, with the agent and model it runs on; the
// chat's row in the calling chat draws them (toollabel.Metadata).
type StartResult struct {
	TurnID     string          `json:"turn_id"`
	State      agent.TurnState `json:"state"`
	Agent      agent.Kind      `json:"agent,omitempty"`
	ModelLabel string          `json:"model_label,omitempty"`
	// Cwd is set for a start with worktree: a project folder of its own.
	Cwd string `json:"cwd,omitempty" doc:"The new worktree's folder, where the chat runs; only with worktree"`
}

// WaitParams names a turn, as chats.start and chats.send return it. TimeoutMS
// is how long to wait; zero is waitDefault, and it is capped at waitMax.
type WaitParams struct {
	TurnID    string `json:"turn_id" doc:"The turn_id chats.send returned"`
	TimeoutMS int    `json:"timeout_ms" doc:"How long to wait; default 50000, at most 300000"`
}

// WaitResult is the turn when it ended or the wait ran out. ChatID is set once
// the agent has named its chat; Reply is its last message.
type WaitResult struct {
	TurnID     string          `json:"turn_id"`
	ChatID     store.ChatID    `json:"chat_id,omitempty"`
	State      agent.TurnState `json:"state"`
	Agent      agent.Kind      `json:"agent,omitempty"`
	ModelLabel string          `json:"model_label,omitempty"`
	Reply      string          `json:"reply,omitempty"`
	Error      string          `json:"error,omitempty"`
}

type ResolveParams struct {
	ChatID   store.ChatID `json:"chat_id" doc:"The chat's id, as chats.list gives it"`
	Resolved bool         `json:"resolved" doc:"true resolves; false reopens"`
}

type ResolveResult struct {
	Chat store.Chat `json:"chat"`
}

type PinParams struct {
	ChatID store.ChatID `json:"chat_id" doc:"The chat's id, as chats.list gives it"`
	Pinned bool         `json:"pinned" doc:"true pins; false unpins"`
}

type PinResult struct {
	Chat store.Chat `json:"chat"`
}

// UpdateParams changes only the fields it sets; see chat.Update.
type UpdateParams struct {
	ChatID store.ChatID `json:"chat_id" doc:"The chat's id, as chats.list gives it"`
	chat.Update
}

type UpdateResult struct {
	Chat store.Chat `json:"chat"`
}

type SubscribeParams struct {
	ChatID     store.ChatID `json:"chat_id"`
	SinceIndex int          `json:"since_index"`

	// Tail opens the chat: the reply carries its newest Limit rows, as a
	// chats.messages tail read would. Have resumes it: the rows after what the
	// device holds, or the newest Limit with reset when that no longer holds.
	// Either ignores since_index. Sent only to a host listing subscribe_cursor;
	// an older one would ignore them and push every row from since_index.
	Tail  bool              `json:"tail,omitempty" doc:"Answer with the newest messages too, and push from there"`
	Have  *store.ChatCursor `json:"have,omitempty" doc:"What the device holds: answer with the rows after it"`
	Limit int               `json:"limit,omitempty" doc:"Messages in the page"`

	// Multi keeps the device's other live chats, for an app with several
	// windows; without it this chat replaces them. A host listing
	// multi_subscribe takes it; an older one replaces them.
	Multi bool `json:"multi,omitempty" doc:"Keep the device's other live chats"`
}

type UnsubscribeParams struct {
	// ChatID is the chat to stop; empty stops every one the device watches.
	ChatID store.ChatID `json:"chat_id,omitempty" doc:"The chat to stop; all of them when left out"`
}

type ViewingParams struct {
	// ChatID holds for 45 seconds, so a device says it again while it's true.
	ChatID store.ChatID `json:"chat_id,omitempty" doc:"The chat the user is looking at; none when left out"`
}
