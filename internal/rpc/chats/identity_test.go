package chats_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatlive"
	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/chatwire"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/rpc/chats"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
)

func chatCall[R any](t *testing.T, r *rpc.Router, method string, params any) R {
	t.Helper()
	data, err := call(t, r, method, params)
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	var out R
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	return out
}

func TestChatAliasesShareRoomCursorAndHistory(t *testing.T) {
	r, th := newRouterHost(t)
	db := th.Config.Store
	const alias = "claude:sess-1"
	id, err := db.ResolveChatID(alias)
	if err != nil {
		t.Fatal(err)
	}
	meta := session.Meta{Agent: agent.KindClaude, ID: "sess-1", Cwd: "/tmp/project", UpdatedAt: time.UnixMilli(2000)}
	rows := []agent.Event{{Kind: agent.EventUserMessage, Text: "question"}, {Kind: agent.EventText, Text: "reply"}, {Kind: agent.EventUserMessage, Text: "next"}}
	if err := db.Sync(meta, rows); err != nil {
		t.Fatal(err)
	}
	const room emit.Room = "chat:" + alias
	events := th.Config.Events
	events.Publish(room, chatlive.Streaming{ChatID: alias, TurnID: "t", Text: "running"}, nil)
	open := func(key store.ChatID, have *store.ChatCursor) chatlive.Live {
		t.Helper()
		live := chatCall[chatlive.Live](t, r, "chats.subscribe", chats.SubscribeParams{ChatID: key, Tail: true, Limit: 1, Multi: true, Have: have})
		if live.Chat == nil || live.Chat.ID != alias || live.Page == nil || live.Page.ChatID != alias || live.Streaming == nil || live.Streaming.ChatID != alias || live.Streaming.Text != "running" {
			t.Fatalf("wrong live snapshot: %+v", live)
		}
		return live
	}
	first := open(alias, nil)
	if first.Page.FirstIndex != 2 || len(first.Page.Events) != 1 {
		t.Fatalf("tail: %+v", first.Page)
	}
	cursor := &store.ChatCursor{CacheEpoch: first.Page.CacheEpoch, Generation: first.Page.Generation, NextIndex: first.Page.NextIndex}
	if live := open(id, cursor); live.Reset || len(live.Page.Events) != 0 {
		t.Fatalf("replayed history: %+v", live.Page)
	}
	if len(events.Members(room)) != 1 || len(events.Members(emit.Room("chat:"+id))) != 0 {
		t.Fatal("split the chat's room")
	}
	page := chatCall[chatwire.Page](t, r, "chats.messages", chats.MessagesParams{ChatID: id, BeforeIndex: &first.Page.FirstIndex, Limit: 1})
	if page.ChatID != alias || len(page.Events) != 2 || page.FirstIndex != 0 || page.Events[1].Text != "reply" {
		t.Fatalf("older page: %+v", page)
	}
	outline := chatCall[chats.OutlineResult](t, r, "chats.outline", chats.ChatParams{ChatID: id})
	if len(outline.Prompts) != 2 || outline.Prompts[1].Index != 2 || outline.Prompts[0].Index != 0 || outline.Generation != page.Generation {
		t.Fatalf("outline: %+v", outline)
	}
	meta.UpdatedAt = time.UnixMilli(3000)
	rows = append(rows, agent.Event{Kind: agent.EventText, Text: "second reply"})
	if err := db.Sync(meta, rows); err != nil {
		t.Fatal(err)
	}
	live := open(id, cursor)
	if live.Reset || len(live.Page.Events) != 1 || live.Page.Events[0].Text != "second reply" {
		t.Fatalf("resume did not return just the new reply: %+v", live.Page)
	}
	cursor.NextIndex = live.Page.NextIndex
	chatCall[rpc.Ack](t, r, "chats.viewing", chats.ViewingParams{ChatID: id})
	if !th.Config.Live.Viewed(alias) {
		t.Fatal("viewing missed the alias")
	}
	for _, key := range []store.ChatID{id, alias} {
		chatCall[rpc.Ack](t, r, "chats.unsubscribe", chats.UnsubscribeParams{ChatID: key})
		if len(events.Members(room)) != 0 {
			t.Fatal("still subscribed")
		}
		if key == id {
			open(id, cursor)
		}
	}
}

func TestChatAliasesShareRetriesAndSelfCheck(t *testing.T) {
	k := keyedRouter(t)
	const alias = "claude:s1"
	if err := k.db.Sync(session.Meta{Agent: agent.KindClaude, ID: "s1", Cwd: k.root, UpdatedAt: time.UnixMilli(1000)}, nil); err != nil {
		t.Fatal(err)
	}
	id, err := k.db.ResolveChatID(alias)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []store.ChatID{id, alias} {
		req := chats.SendParams{ChatID: key, IdempotencyKey: "send-once"}
		req.Turn.Prompt = "next"
		got := chatCall[chats.SendResult](t, k.r, "chats.send", req)
		if got.TurnID != "turn-1" || k.rec.runs != 1 || k.rec.last.ChatID != alias || k.rec.last.SessionID != "s1" || k.rec.last.Agent != agent.KindClaude {
			t.Fatalf("send via %q: %+v, %d runs", key, got, k.rec.runs)
		}
		other := store.ChatID(alias)
		if key == alias {
			other = id
		}
		c := rpc.Caller{Scope: rpc.ScopeLocal, Agent: &rpc.AgentCaller{ChatID: string(other)}}
		body, _ := json.Marshal(req)
		for _, method := range []string{"chats.send", "chats.stop"} {
			if _, err := k.r.Call(t.Context(), c, method, body); !errors.Is(err, errkind.ErrDenied) {
				t.Fatalf("%s to self: %v", method, err)
			}
		}
		if c.Agent.ChatID != string(other) {
			t.Fatal("changed the caller")
		}
	}
	c := rpc.Caller{Scope: rpc.ScopeLocal, Agent: &rpc.AgentCaller{ChatID: string(id)}}
	if _, err := k.start(t, c, "child", ""); err != nil {
		t.Fatal(err)
	}
	if k.rec.last.Parent != alias || c.Agent.ChatID != string(id) {
		t.Fatalf("parent = %q, caller = %q", k.rec.last.Parent, c.Agent.ChatID)
	}
}

func TestAssignedChatMarksParentAndUnknownID(t *testing.T) {
	r, th := newRouterHost(t)
	db := th.Config.Store
	const alias = "claude:sess-1"
	id, err := db.ResolveChatID(alias)
	if err != nil {
		t.Fatal(err)
	}
	pinned := chatCall[chats.PinResult](t, r, "chats.pin", chats.PinParams{ChatID: id, Pinned: true})
	if pinned.Chat.ID != alias || pinned.Chat.PinnedAt == nil {
		t.Fatalf("pin: %+v", pinned)
	}
	if err := db.Sync(session.Meta{Agent: agent.KindCodex, ID: "sess-1", UpdatedAt: time.UnixMilli(2000)}, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.SetChatParent("codex:sess-1", alias); err != nil {
		t.Fatal(err)
	}
	children := chatCall[chats.ListResult](t, r, "chats.list", chats.ListParams{Query: chats.Query{Parent: id}})
	if len(children.Chats) != 1 || children.Chats[0].ParentID != alias || children.Chats[0].ID != "codex:sess-1" || children.Chats[0].PinnedAt != nil {
		t.Fatalf("children: %+v", children)
	}
	for _, missing := range []store.ChatID{"0123456789abcdef0123456789abcdef", "0a9844e4-00ff-404c-bb2d-466a991f22ad"} {
		for _, method := range []string{"chats.info", "chats.pin", "chats.subscribe", "chats.send", "chats.delete"} {
			if _, err := call(t, r, method, chats.ChatParams{ChatID: missing}); !errors.Is(err, rpc.ErrNotFound) {
				t.Fatalf("%s(%q): %v", method, missing, err)
			}
		}
	}
	if list := chatCall[chats.ListResult](t, r, "chats.list", chats.ListParams{}); len(list.Chats) != 1 || list.Chats[0].ID != alias {
		t.Fatal("lookup changed the drawer")
	}
}

func TestLocalCallerAfterSwitch(t *testing.T) {
	k := keyedRouter(t)
	const alias, native = "claude:original", "codex:second"
	at := time.Now()
	first := store.Entry{Meta: session.Meta{Agent: agent.KindClaude, ID: "original", Cwd: k.root, UpdatedAt: at}}
	if err := k.db.Sync(first.Meta, nil); err != nil {
		t.Fatal(err)
	}
	id, err := k.db.ResolveChatID(alias)
	if err != nil {
		t.Fatal(err)
	}
	src := map[store.ChatID]store.Entry{alias: first, native: {Meta: session.Meta{Agent: agent.KindCodex, ID: "second", Cwd: k.root, UpdatedAt: at}}}
	if err := k.db.CommitSwitch(id, chatswitch.Head{Agent: agent.KindClaude}, native, at, src, nil); err != nil {
		t.Fatal(err)
	}
	c := rpc.Caller{Scope: rpc.ScopeLocal, Agent: &rpc.AgentCaller{ChatID: native}}
	if _, err := k.start(t, c, "child", ""); err != nil {
		t.Fatal(err)
	}
	if k.rec.last.Parent != alias || c.Agent.ChatID != native {
		t.Fatalf("parent = %q, caller = %q", k.rec.last.Parent, c.Agent.ChatID)
	}
	body, _ := json.Marshal(chats.ChatParams{ChatID: id})
	if _, err := k.r.Call(t.Context(), c, "chats.stop", body); !errors.Is(err, errkind.ErrDenied) {
		t.Fatalf("stopping own chat: %v", err)
	}
	c.Agent.ChatID = alias
	if _, err := k.start(t, c, "closed", ""); !errors.Is(err, errkind.ErrDenied) {
		t.Fatalf("closed caller: %v", err)
	}
}

// A plugin names the chat its start goes under by any of that chat's ids, and
// the child is saved under the one id the apps list the parent by.
func TestAPluginStartsAChatUnderAParent(t *testing.T) {
	k := keyedRouter(t)
	const alias, native = "claude:original", "codex:second"
	at := time.Now()
	first := store.Entry{Meta: session.Meta{Agent: agent.KindClaude, ID: "original", Cwd: k.root, UpdatedAt: at}}
	if err := k.db.Sync(first.Meta, nil); err != nil {
		t.Fatal(err)
	}
	id, err := k.db.ResolveChatID(alias)
	if err != nil {
		t.Fatal(err)
	}
	src := map[store.ChatID]store.Entry{alias: first, native: {Meta: session.Meta{Agent: agent.KindCodex, ID: "second", Cwd: k.root, UpdatedAt: at}}}
	if err := k.db.CommitSwitch(id, chatswitch.Head{Agent: agent.KindClaude}, native, at, src, nil); err != nil {
		t.Fatal(err)
	}
	start := func(c rpc.Caller, parent store.ChatID) error {
		t.Helper()
		params := map[string]any{"cwd": k.root, "agent": "codex", "turn": map[string]any{"prompt": "port it"}}
		if parent != "" {
			params["parent_id"] = parent
		}
		b, _ := json.Marshal(params)
		_, err := k.r.Call(t.Context(), c, "chats.start", b)
		return err
	}
	plugin := rpc.Caller{Device: "host", Scope: rpc.ScopeLocal, Plugin: "catchup"}
	for _, parent := range []store.ChatID{id, alias, native} {
		if err := start(plugin, parent); err != nil {
			t.Fatalf("parent %q: %v", parent, err)
		}
		if k.rec.last.Parent != alias {
			t.Errorf("parent %q was kept as %q, want %q", parent, k.rec.last.Parent, alias)
		}
	}
	if err := start(plugin, ""); err != nil || k.rec.last.Parent != "" {
		t.Errorf("no parent_id: parent %q, err %v", k.rec.last.Parent, err)
	}
	runs := k.rec.runs
	for _, missing := range []store.ChatID{"claude:gone", "0123456789abcdef0123456789abcdef"} {
		if err := start(plugin, missing); !errors.Is(err, errkind.ErrNotFound) {
			t.Errorf("parent %q: %v, want not found", missing, err)
		}
	}
	agentCaller := rpc.Caller{Device: "host", Scope: rpc.ScopeLocal, Agent: &rpc.AgentCaller{ChatID: native}}
	for name, c := range map[string]rpc.Caller{"a device": phone, "an agent": agentCaller} {
		if err := start(c, alias); !errors.Is(err, errkind.ErrInvalid) {
			t.Errorf("%s naming a parent: %v, want invalid", name, err)
		}
	}
	if k.rec.runs != runs {
		t.Error("a refused start ran")
	}
}
