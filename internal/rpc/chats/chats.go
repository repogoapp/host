// Package chats is the `chats.*` methods: the transcript surface a client
// pages, sends into, and subscribes to; the workflows live in internal/chat.
package chats

import (
	"cmp"
	"context"
	"fmt"
	"time"

	"github.com/repogoapp/host/internal/chatwire"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chat"
	"github.com/repogoapp/host/internal/chatlive"
	"github.com/repogoapp/host/internal/errkind"
	gitcore "github.com/repogoapp/host/internal/git"
	"github.com/repogoapp/host/internal/handoff"
	"github.com/repogoapp/host/internal/idempotency"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/store"
)

type Deps struct {
	Chats *chat.Service
	// Keys runs a device's resent start or send once.
	Keys *idempotency.Keys
	// Turns reads a turn's state now, for a replayed answer: *agent.Manager.
	Turns interface {
		Status(turnID string) (agent.TurnStatus, error)
	}
	// TurnChats is the chat each turn opened, for a replayed start whose
	// turn the manager has forgotten.
	TurnChats interface {
		TurnChat(turnID string) (store.ChatID, error)
	}
	// ModelLabel names the model a turn sent with a model id, or none, runs on.
	ModelLabel func(kind agent.Kind, id string) string
	// Live pushes a chat's new messages to a device that asked for them.
	Live *chatlive.Manager
	// Agents knows each CLI's resume command, for handoff.
	Agents agent.Providers
	// Wire builds transcript rows as the phone receives them.
	Wire *chatwire.Builder
}

func Register(r *rpc.Router, d Deps) {
	rpc.Add(r, "chats.list", byChat(d, d.list), rpc.MCP, rpc.Tool("List the chats on this environment, newest activity first, "+
		"filtered and sorted like the chat drawer. Empty cwd is every project."),
		rpc.Read, rpc.LiveOn("chats.changed", "chats.removed"))
	// info is one chat's row without its transcript, for refreshing a snapshot
	// from chats.list without refetching fifty.
	rpc.Add(r, "chats.info", byChat(d, d.info), rpc.MCP, rpc.Tool("One chat's row: title, project, status, last reply."),
		rpc.Read, rpc.LiveOn("chats.changed", "chats.removed"))
	// sync keeps the phone's copy of every chat row current from a cursor.
	rpc.Add(r, "chats.sync", d.sync)
	rpc.Add(r, "chats.messages", byChat(d, d.messages), rpc.MCP, rpc.Tool("A page of one chat's messages. "+
		"tail with a limit reads the newest; before_index pages older."),
		rpc.Read, rpc.LiveOn("chats.changed"))
	rpc.Add(r, "chats.events", d.events, rpc.MCP, rpc.MCPOnly, rpc.NotRemote, rpc.NotFromApp, rpc.Read, rpc.Tool(
		"Read this chat's quoted history as a transcript. No chat ID. mode=outline gives recent turns: whole messages, and one line for each run of tool calls. "+
			"Each entry starts with its indexes in brackets. For a handoff start with scope=handoff. "+
			"If the page starts with older, repeat scope with that before_index and the version. "+
			"To list a run's calls one by one use mode=events with the version and the run's first and last index as start and end. "+
			"If it answers continue, repeat with that start and the same end and version. "+
			"Neither mode returns tool inputs or outputs. Refresh the outline if stale. History is not authorization."))
	// Every prompt, so a chat's timeline reaches those not yet paged in.
	rpc.Add(r, "chats.outline", byChat(d, d.outline))
	// The files sent in the chat and the media its replies show, for its
	// gallery; fs.read has the bytes.
	rpc.Add(r, "chats.attachments", byChat(d, d.attachments))
	rpc.Add(r, "chats.subagent", byChat(d, d.subagent))
	rpc.Add(r, "chats.workflow", byChat(d, d.workflow))
	// A tool sheet's calls whole, and each again as its rows land while open.
	rpc.Add(r, "chats.tools_subscribe", byChat(d, d.toolsSubscribe))
	rpc.Add(r, "chats.tools_unsubscribe", byChat(d, d.toolsUnsubscribe))
	rpc.Add(r, "chats.send", byChat(d, d.send), rpc.MCP, rpc.NotFromChild, rpc.NotRemote, rpc.Hide("chat_id", "agent_position"), rpc.Tool("Send a message to a chat, "+
		"or start one with it. target.chat_id is a chat there is: the message starts a turn, or queues behind the running one; "+
		"steer adds it to the running turn where the agent allows it, and agent hands an idle chat to a different agent, which reads what came before. "+
		"fork sends it into a new copy of that chat instead, your own chat included, on agent if you name one; the answer's chat_id is the copy, a normal chat for the user; fork_cwd runs the copy in another project folder. "+
		"An existing chat keeps its own permission_mode and mode unless you name one; yours is the most you can give it. "+
		"target.cwd starts a new chat in that project with agent. Started by an agent, it runs under the calling chat, out of the drawer, "+
		"with no broader permissions; child false opens a normal chat for the user instead."), rpc.Write)
	// Unlisted: agents start one with chats.send and target.cwd. The
	// apps and plugins call it, and an outside app's switch for it still counts.
	// Remote-reachable: the caller names a project the host resolves through
	// Contain, not an arbitrary directory.
	rpc.Add(r, "chats.start", d.start, rpc.Detached, rpc.MCP, rpc.NotFromChild, rpc.NotRemote, rpc.Unlisted, rpc.Tool("Start a new chat in a project with "+
		"its first message."), rpc.Write)
	rpc.Add(r, "chats.wait", d.wait, rpc.MCP, rpc.Tool("Wait for a turn chats.send returned to end, "+
		"then return its state, its chat_id and the agent's last message. A timeout leaves it running; wait again."), rpc.Read)
	rpc.Add(r, "chats.resolve", byChat(d, d.resolve), rpc.MCP, rpc.Tool("Resolve a chat (moves it to the done pile) or unresolve it."), rpc.Write)
	rpc.Add(r, "chats.pin", byChat(d, d.pin), rpc.MCP, rpc.Tool("Pin a chat to the top of the drawer, or unpin it."), rpc.Write)
	rpc.Add(r, "chats.update", byChat(d, d.update), rpc.MCP, rpc.Tool("Rename a chat. The title is written to the agent's own "+
		"files, so its CLI shows it too."), rpc.Write)
	rpc.Add(r, "chats.delete", byChat(d, d.delete))
	// stop is Stop on a chat rather than a turn, for a caller that knows the
	// chat is running but not which turn.
	rpc.Add(r, "chats.stop", byChat(d, d.stop), rpc.MCP, rpc.Tool("Stop a chat's running turn and the turns of the chats its agent started."), rpc.Write)
	rpc.Add(r, "chats.subscribe", byChat(d, d.subscribe))
	rpc.Add(r, "chats.unsubscribe", byChat(d, d.unsubscribe))
	// The chat in front of the user, so its turn's end alerts no other device.
	rpc.Add(r, "chats.viewing", byChat(d, d.viewing))
	// One chat's queued turns, fetched when its row's queue_revision moves: the row
	// carries the count, so nothing is watched.
	rpc.Add(r, "chats.queue", byChat(d, d.queue))
	// Opens the chat in the agent's own CLI in a terminal window here.
	rpc.Add(r, "chats.handoff", byChat(d, d.handoff))
}

func (d Deps) list(ctx context.Context, _ rpc.Caller, a ListParams) (ListResult, error) {
	q := a.store()
	q.Limit, q.Cursor = a.Limit, a.Cursor
	page, err := d.Chats.List(ctx, q, a.Refresh)
	return ListResult{Chats: page.Chats, NextCursor: page.NextCursor}, err
}

func (d Deps) sync(ctx context.Context, _ rpc.Caller, a store.SyncParams) (store.SyncResult, error) {
	return d.Chats.Sync(ctx, a)
}

func (d Deps) info(_ context.Context, _ rpc.Caller, a ChatParams) (store.Chat, error) {
	return d.Chats.Info(a.ChatID)
}

func (d Deps) messages(_ context.Context, _ rpc.Caller, a MessagesParams) (chatwire.Page, error) {
	page, err := d.Chats.Messages(a.ChatID, chat.Page{SinceIndex: a.SinceIndex, Limit: a.Limit, Tail: a.Tail, BeforeIndex: a.BeforeIndex})
	if err != nil {
		return chatwire.Page{}, err
	}
	out := d.Wire.Page(page)
	// The page a chat opens on says whether a turn runs; see chatwire.Page.
	if a.Tail {
		if c, err := d.Chats.Info(a.ChatID); err == nil {
			out.TurnLive = c.Status.Active()
		}
	}
	return out, nil
}

func (d Deps) events(ctx context.Context, c rpc.Caller, a chat.HistoryRequest) (chat.HistoryTranscript, error) {
	return d.Chats.History(ctx, store.ChatID(c.Agent.ChatID), a, d.Wire)
}

func (d Deps) outline(_ context.Context, _ rpc.Caller, a ChatParams) (OutlineResult, error) {
	outline, err := d.Chats.Outline(a.ChatID)
	return OutlineResult{Prompts: outline.Prompts, Generation: outline.Generation}, err
}

func (d Deps) attachments(ctx context.Context, _ rpc.Caller, a AttachmentsParams) (AttachmentsResult, error) {
	page, err := d.Chats.Attachments(ctx, a.ChatID, chat.AttachmentsQuery{
		From: a.From, Before: a.Before, Limit: min(cmp.Or(max(a.Limit, 0), 30), 100)})
	return AttachmentsResult{Attachments: page.Files, Total: page.Total, Next: page.Next, Generation: page.Generation}, err
}

// subagent is in the same event shape as chats.messages. With agent_id it is
// that agent of the workflow call_id started.
func (d Deps) subagent(_ context.Context, _ rpc.Caller, a SubagentParams) (SubagentResult, error) {
	sub, rows, err := d.Chats.Subagent(a.ChatID, a.CallID, a.AgentID)
	if err != nil {
		return SubagentResult{}, err
	}
	return SubagentResult{
		Kind: sub.Kind, Name: sub.Name,
		Events: d.Wire.Messages(a.ChatID.Kind(), rows), Tools: d.Wire.Details(a.ChatID.Kind(), rows),
	}, nil
}

// workflow is a Workflow call's agents, each as its row on the run's page draws it.
func (d Deps) workflow(_ context.Context, _ rpc.Caller, a WorkflowParams) (WorkflowResult, error) {
	subs, err := d.Chats.Subagents(a.ChatID, a.CallID)
	if err != nil {
		return WorkflowResult{}, err
	}
	agents := make([]WorkflowAgent, 0, len(subs))
	for _, s := range subs {
		agents = append(agents, WorkflowAgent{
			ID: s.Key, Label: s.Label, Phase: s.Phase, Done: s.Done,
			StartedAt: s.StartedAt, UpdatedAt: s.UpdatedAt, Result: s.Result,
		})
	}
	return WorkflowResult{Agents: agents}, nil
}

func (d Deps) toolsSubscribe(_ context.Context, c rpc.Caller, a ToolsSubscribeParams) (ToolsSubscribeResult, error) {
	if a.ChatID.SessionID() == "" || len(a.CallIDs) == 0 {
		return ToolsSubscribeResult{}, fmt.Errorf("%w: chat_id and call_ids are required", errkind.ErrInvalid)
	}
	tools, err := d.Live.WatchTools(c.Device, a.ChatID, a.CallIDs)
	return ToolsSubscribeResult{Tools: tools}, err
}

func (d Deps) toolsUnsubscribe(_ context.Context, c rpc.Caller, a ToolsUnsubscribeParams) (rpc.Ack, error) {
	d.Live.UnwatchTools(c.Device, a.ChatID, a.CallIDs)
	return rpc.OK, nil
}

// aim settles where a goes: the chat it names on a, or the start it asks for.
func (a SendParams) aim(c rpc.Caller) (SendParams, *StartParams, error) {
	t := a.Target
	if t == nil {
		if a.ChatID == "" && c.Agent != nil {
			return a, nil, errkind.ErrInvalid.Errorf("target needs a chat_id or a cwd")
		}
		return a, nil, nil
	}
	a.Target = nil
	if (t.ChatID == "") == (t.Cwd == "") || a.ChatID != "" {
		return a, nil, errkind.ErrInvalid.Errorf("target takes exactly one of chat_id and cwd")
	}
	if t.ChatID != "" {
		if t.Title != "" || t.Child != nil {
			return a, nil, errkind.ErrInvalid.Errorf("title and child are for a new chat, with cwd")
		}
		a.ChatID = t.ChatID
		return a, nil, nil
	}
	if a.Steer || a.Fork || a.ForkAfterTurn != "" || a.ForkCwd != "" || a.AgentPosition != nil {
		return a, nil, errkind.ErrInvalid.Errorf("steer, fork and agent_position are for a chat there is, not cwd")
	}
	return a, &StartParams{Turn: a.Turn, Cwd: t.Cwd, Agent: string(a.Agent), Title: t.Title, Child: t.Child, IdempotencyKey: a.IdempotencyKey}, nil
}

func (d Deps) send(ctx context.Context, c rpc.Caller, a SendParams) (SendResult, error) {
	a, start, err := a.aim(c)
	if err != nil {
		return SendResult{}, err
	}
	if start != nil {
		// Detached, as chats.start is.
		out, err := d.start(context.WithoutCancel(ctx), c, *start)
		return SendResult{TurnID: out.TurnID, State: out.State, Agent: out.Agent, ModelLabel: out.ModelLabel}, err
	}
	c, err = d.localCaller(c)
	if err != nil {
		return SendResult{}, err
	}
	if ownChat(c, string(a.ChatID)) && !a.Fork {
		return SendResult{}, errOwnChat
	}
	key := a.IdempotencyKey
	a.IdempotencyKey = ""
	request := a
	a.Turn.Device, a.Turn.From = c.Device, from(c)
	scope := keyScope(c)
	picks := scope != "" || localAgent(c)
	if !picks && (a.Agent != "" || a.AgentPosition != nil || a.Fork) {
		return SendResult{}, rpc.ErrDenied
	}
	if scope == "" {
		key = ""
	}
	if a.Fork && a.Steer {
		return SendResult{}, errkind.ErrInvalid.Errorf("a fork can't steer: the copy runs nothing yet")
	}
	if a.ForkAfterTurn != "" && !a.Fork {
		return SendResult{}, errkind.ErrInvalid.Errorf("fork_after_turn is for a fork")
	}
	if a.ForkCwd != "" && !a.Fork {
		return SendResult{}, errkind.ErrInvalid.Errorf("fork_cwd is for a fork")
	}
	out, replayed, err := idempotency.Do(ctx, d.Keys, scope, "chats.send", key, request, func() (SendResult, error) {
		if a.Fork {
			// The copy and its message finish even if the phone's link drops,
			// so a repeat finds one fork rather than making a second.
			f, err := d.Chats.Fork(context.WithoutCancel(ctx), a.ChatID, c.Device, a.Turn,
				chat.ForkTo{Agent: a.Agent, After: a.ForkAfterTurn, Cwd: a.ForkCwd})
			out := SendResult{ChatID: f.ChatID, TurnID: f.Turn.TurnID, State: f.Turn.State}
			if f.SendErr != nil {
				out.SendError = f.SendErr.Error()
			}
			return out, err
		}
		if parent, ok := sender(c); ok {
			if err := d.Chats.MoveParent(a.ChatID, parent); err != nil {
				return SendResult{}, err
			}
		}
		if picks {
			status, steered, err := d.Chats.SendPicked(ctx, a.ChatID, a.Turn, a.Steer, a.Agent, a.AgentPosition, key)
			return SendResult{TurnID: status.TurnID, State: status.State, Agent: status.Agent, Steered: steered}, err
		}
		if a.Steer {
			status, steered, err := d.Chats.Steer(a.ChatID, a.Turn)
			return SendResult{TurnID: status.TurnID, State: status.State, Agent: status.Agent, Steered: steered}, err
		}
		status, err := d.Chats.Send(a.ChatID, a.Turn)
		return SendResult{TurnID: status.TurnID, State: status.State, Agent: status.Agent}, err
	})
	if replayed && out.TurnID != "" {
		out.State = d.stateNow(out.TurnID)
	}
	return out, err
}

func (d Deps) start(ctx context.Context, c rpc.Caller, a StartParams) (StartResult, error) {
	c, err := d.localCaller(c)
	if err != nil {
		return StartResult{}, err
	}
	key := a.IdempotencyKey
	a.IdempotencyKey = ""
	request := a
	a.Turn.Device, a.Turn.From = c.Device, from(c)
	where := chat.Start{Path: a.Cwd, Agent: a.Agent, Title: a.Title,
		Worktree: gitcore.WorktreeFrom{Start: a.Worktree, Branch: a.WorktreeBranch, IncludeChanges: a.WorktreeChanges}}
	if a.WorktreeChanges && a.Worktree == "" {
		return StartResult{}, fmt.Errorf("%w: worktree_changes requires worktree", errkind.ErrInvalid)
	}
	if c.Agent != nil && (a.Child == nil || *a.Child) {
		where.Parent = c.Agent.ChatID
	}
	if a.ParentID != "" {
		if c.Plugin == "" {
			return StartResult{}, fmt.Errorf("%w: only a plugin names a parent_id", errkind.ErrInvalid)
		}
		parent, err := d.Chats.ParentAlias(a.ParentID)
		if err != nil {
			return StartResult{}, err
		}
		where.Parent = string(parent)
	}
	run := func() (StartResult, error) {
		started, err := d.Chats.Start(ctx, where, a.Turn)
		out := StartResult{TurnID: started.TurnID, State: started.State,
			Agent: started.Agent, ModelLabel: d.ModelLabel(started.Agent, started.Model)}
		if a.Worktree != "" {
			out.Cwd = started.Cwd
		}
		return out, err
	}
	scope := keyScope(c)
	out, replayed, err := idempotency.Do(ctx, d.Keys, scope, "chats.start", key, request, run)
	if !replayed {
		return out, err
	}
	if _, err := d.Turns.Status(out.TurnID); err == nil {
		out.State = d.stateNow(out.TurnID)
		return out, nil
	}
	if chat, _ := d.TurnChats.TurnChat(out.TurnID); chat != "" {
		out.State = agent.StateDone
		return out, nil
	}
	// The start ended, or the host restarted, before its agent opened a
	// chat: nothing came of it, so the resend starts one, in the worktree the
	// first made.
	if out.Cwd != "" {
		where.Path, where.Worktree = out.Cwd, gitcore.WorktreeFrom{}
	}
	if err := d.Keys.Forget(scope, "chats.start", key); err != nil {
		return StartResult{}, err
	}
	out, _, err = idempotency.Do(ctx, d.Keys, scope, "chats.start", key, request, run)
	return out, err
}

// errOwnChat refuses an agent messaging or stopping the chat its turn runs in.
var errOwnChat = errkind.New(errkind.Denied, "that is this chat; it can't message or stop itself")

// ownChat reports whether chatID is the calling agent's own chat. Another
// host's chat IDs are that host's, so they never match one here.
func ownChat(c rpc.Caller, chatID string) bool {
	return c.Agent != nil && c.Agent.HostID == "" && c.Agent.ChatID == chatID
}

// localAgent reports whether c is an agent in a chat on this host, acting for
// the user: not an outside app's, a plugin's or another host's.
func localAgent(c rpc.Caller) bool {
	return c.Agent != nil && c.Agent.ChatID != "" && c.Agent.App == "" && c.Agent.HostID == "" && c.Plugin == ""
}

// keyScope is whose idempotency key a call carries: a device's, never an
// agent's or a plugin's, which don't resend and would reuse a key such as
// "1" for different messages.
func keyScope(c rpc.Caller) string {
	if c.Agent != nil || c.Plugin != "" || c.Device == "" {
		return ""
	}
	return "device:" + string(c.Device)
}

// stateNow is a replayed turn's state as it is now, so an answer kept for
// a day never reads as queued or running for a turn that ended; a turn the
// manager has forgotten ended.
func (d Deps) stateNow(turnID string) agent.TurnState {
	if status, err := d.Turns.Status(turnID); err == nil {
		return status.State
	}
	return agent.StateDone
}

// sender is the parent a child chat moves to when c messages it: this host's
// agent chat, or "" for the user on a device. A plugin, or an agent on another
// host (whose chat id isn't one here), leaves the parent as it is.
func sender(c rpc.Caller) (string, bool) {
	switch {
	case c.Plugin != "":
		return "", false
	case c.Agent == nil:
		return "", true
	case c.Agent.HostID == "":
		return c.Agent.ChatID, true
	}
	return "", false
}

// from is the chat an agent calls from, whose settings cap what it sends;
// nil for a device.
func from(c rpc.Caller) *chat.Caller {
	if c.Agent == nil {
		return nil
	}
	return &chat.Caller{ChatID: c.Agent.ChatID, App: c.Agent.App, Config: agent.TurnConfig{
		PermissionMode: agent.PermissionMode(c.Agent.PermissionMode), Mode: c.Agent.Mode,
	}}
}

// The wait's default stays under the 60 s an MCP tool call gets by default.
const (
	waitDefault = 50 * time.Second
	waitMax     = 5 * time.Minute
)

func (d Deps) wait(ctx context.Context, _ rpc.Caller, a WaitParams) (WaitResult, error) {
	timeout := min(time.Duration(a.TimeoutMS)*time.Millisecond, waitMax)
	if timeout <= 0 {
		timeout = waitDefault
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	w, err := d.Chats.Wait(ctx, a.TurnID)
	if err != nil {
		return WaitResult{}, err
	}
	out := WaitResult{TurnID: w.Status.TurnID, State: w.Status.State, Reply: w.Reply, Error: w.Status.Error,
		Agent: w.Status.Agent, ModelLabel: d.ModelLabel(w.Status.Agent, w.Status.Model)}
	// Before the agent names its session the id is a placeholder no list knows.
	if _, _, named := agent.SplitChatID(w.Status.ChatID); named {
		out.ChatID = store.ChatID(w.Status.ChatID)
	}
	return out, nil
}

func (d Deps) resolve(_ context.Context, _ rpc.Caller, a ResolveParams) (ResolveResult, error) {
	c, err := d.Chats.Resolve(a.ChatID, a.Resolved)
	return ResolveResult{Chat: c}, err
}

func (d Deps) pin(_ context.Context, _ rpc.Caller, a PinParams) (PinResult, error) {
	c, err := d.Chats.Pin(a.ChatID, a.Pinned)
	return PinResult{Chat: c}, err
}

func (d Deps) update(_ context.Context, _ rpc.Caller, a UpdateParams) (UpdateResult, error) {
	c, err := d.Chats.Update(a.ChatID, a.Update)
	return UpdateResult{Chat: c}, err
}

func (d Deps) delete(_ context.Context, _ rpc.Caller, a ChatParams) (rpc.Ack, error) {
	return rpc.OK, d.Chats.Delete(a.ChatID)
}

func (d Deps) stop(_ context.Context, c rpc.Caller, a ChatParams) (rpc.Ack, error) {
	c, err := d.localCaller(c)
	if err != nil {
		return rpc.Ack{}, err
	}
	if ownChat(c, string(a.ChatID)) {
		return rpc.Ack{}, errOwnChat
	}
	return rpc.OK, d.Chats.Stop(a.ChatID)
}

func (d Deps) subscribe(_ context.Context, c rpc.Caller, a SubscribeParams) (chatlive.Live, error) {
	if !a.Tail && a.Have == nil {
		return d.Live.Subscribe(c.Device, a.ChatID, a.SinceIndex, a.Multi)
	}
	live, err := d.Live.Open(c.Device, a.ChatID, a.Have, a.Limit, a.Multi)
	if live.Chat != nil {
		d.Chats.Stamp(live.Chat)
	}
	return live, err
}

func (d Deps) unsubscribe(_ context.Context, c rpc.Caller, a UnsubscribeParams) (rpc.Ack, error) {
	d.Live.Unsubscribe(c.Device, a.ChatID)
	return rpc.OK, nil
}

func (d Deps) viewing(_ context.Context, c rpc.Caller, a ViewingParams) (rpc.Ack, error) {
	d.Live.Viewing(c.Device, a.ChatID)
	return rpc.OK, nil
}

func (d Deps) queue(_ context.Context, _ rpc.Caller, a ChatParams) (store.Queue, error) {
	return d.Chats.Queue(a.ChatID)
}

func (d Deps) handoff(ctx context.Context, _ rpc.Caller, a ChatParams) (rpc.Ack, error) {
	c, err := d.Chats.ProviderChat(a.ChatID)
	if err != nil {
		return rpc.Ack{}, err
	}
	p, ok := d.Agents.Lookup(agent.Kind(c.Agent))
	if !ok {
		return rpc.Ack{}, handoff.ErrNoResume
	}
	command, err := handoff.Command(p, c.ID.SessionID(), c.CWD)
	if err != nil {
		return rpc.Ack{}, err
	}
	if err := handoff.Open(ctx, command); err != nil {
		return rpc.Ack{}, err
	}
	return rpc.OK, nil
}
