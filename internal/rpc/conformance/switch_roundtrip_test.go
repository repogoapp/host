package conformance_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agents"
	"github.com/repogoapp/host/internal/chatlive"
	"github.com/repogoapp/host/internal/chatwire"
	"github.com/repogoapp/host/internal/emit"
	hostpkg "github.com/repogoapp/host/internal/host"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/rpc/chats"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/testhost"
	"github.com/repogoapp/host/internal/testwait"
)

type switchFiles struct {
	dir  string
	kind agent.Kind
}

func (p switchFiles) Kind() agent.Kind { return p.kind }
func (p switchFiles) Available() error { return nil }
func (p switchFiles) List() ([]session.Meta, error) {
	files, err := os.ReadDir(p.dir)
	if err != nil {
		return nil, err
	}
	var result []session.Meta
	for _, f := range files {
		st, err := f.Info()
		if err != nil {
			return nil, err
		}
		result = append(result, session.Meta{Agent: p.kind, ID: f.Name(), Cwd: "/srv/demo", Path: filepath.Join(p.dir, f.Name()), SizeBytes: st.Size(), UpdatedAt: st.ModTime()})
	}
	return result, nil
}
func (p switchFiles) ParseLine(b []byte) ([]agent.Event, string) {
	msg := strings.TrimSpace(string(b))
	if msg == "" || strings.HasPrefix(msg, "#") {
		return nil, ""
	}
	return []agent.Event{{Kind: agent.EventUserMessage, Text: msg}, {Kind: agent.EventText, Text: "reply " + msg}}, ""
}
func (p switchFiles) appendTurn(id, prompt string) error {
	f, err := os.OpenFile(filepath.Join(p.dir, id), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(prompt + "\n")
	return errors.Join(err, f.Close())
}
func (p switchFiles) Send(_ context.Context, r agent.TurnRequest, io agent.TurnIO) (agent.Result, error) {
	if want := map[string]string{"two": "one", "three": "two", "four": "three"}[r.Prompt]; want != "" {
		if r.Handoff == nil || !strings.Contains(r.Handoff.Text, "reply "+want) || strings.Count(r.Handoff.Text, "reply ") != 1 {
			return agent.Result{}, errors.New("incorrect handoff window")
		}
	}
	if r.SessionID == "" {
		r.SessionID = "another"
	} else if r.ChatID != agent.ChatID(p.kind, r.SessionID) {
		return agent.Result{}, errors.New("wrong session key")
	}
	if err := io.Session(r.SessionID, ""); err != nil {
		return agent.Result{}, err
	}
	return agent.Result{SessionID: r.SessionID}, p.appendTurn(r.SessionID, r.Prompt)
}

type threadFiles struct {
	switchFiles
	opened func(context.Context) error
}

func (p *threadFiles) Send(ctx context.Context, r agent.TurnRequest, io agent.TurnIO) (agent.Result, error) {
	if r.SessionID == "" {
		r.SessionID = "server-chosen"
		if err := p.appendTurn(r.SessionID, "# created"); err != nil {
			return agent.Result{}, err
		}
		if err := p.opened(ctx); err != nil {
			return agent.Result{}, err
		}
		r.ChatID = agent.ChatID(p.kind, r.SessionID)
	}
	return p.switchFiles.Send(ctx, r, io)
}

func TestSwitchRoundTrip(t *testing.T) {
	state := t.TempDir()
	a := switchFiles{t.TempDir(), agent.KindClaude}
	b := &threadFiles{switchFiles: switchFiles{t.TempDir(), agent.KindCodex}}
	if err := a.appendTurn("first", "one"); err != nil {
		t.Fatal(err)
	}
	const alias store.ChatID = "claude:first"
	const thread store.ChatID = "codex:server-chosen"
	var id store.ChatID
	var cursor store.ChatCursor
	var last chats.SendResult
	var request map[string]any
	for _, phase := range []string{"switch", "restart"} {
		if !t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			h := testhost.New(t, func(cfg *hostpkg.Config) {
				cfg.State = state
				build := cfg.Agents
				cfg.Agents = func(d agent.Dependencies) (*agents.Registry, error) {
					reg, err := build(d)
					if err == nil {
						reg.Adapters = []agent.Adapter{a, b}
						reg.Sessions = []session.Provider{a, b}
					}
					return reg, err
				}
			})
			db := h.Config.Store
			b.opened = func(ctx context.Context) error {
				h.ChatDeps.Sync.Once(ctx)
				if got, err := db.ResolveChatID(thread); err == nil && got != "" {
					return errors.New("new thread imported before reservation")
				}
				return nil
			}
			call := switchLoopback(t, ctx, h)
			h.ChatDeps.Sync.Once(ctx)
			resolved, err := db.ResolveChatID(alias)
			if err != nil || resolved == "" || id != "" && id != resolved {
				t.Fatalf("resolved %q, want %q: %v", resolved, id, err)
			}
			id = resolved
			send := func(position int, to agent.Kind, prompt string) {
				request = map[string]any{"chat_id": alias, "agent_position": position, "agent": to, "turn": map[string]any{"prompt": prompt, "config": map[string]any{"model": "model-" + prompt}}, "idempotency_key": prompt}
				call("send", request, &last)
				if last.TurnID == "" {
					t.Fatal(last)
				}
				testwait.For(t, "settled handoff", func() bool { return h.Config.Runner.ActiveChats() == 0 })
				h.ChatDeps.Sync.Once(ctx)
			}
			if phase == "switch" {
				var initial chatlive.Live
				call("subscribe", chats.SubscribeParams{ChatID: alias, Tail: true, Limit: 20}, &initial)
				if initial.Page == nil || initial.Page.NextIndex != 2 {
					t.Fatal(initial)
				}
				cursor = store.ChatCursor{CacheEpoch: initial.Page.CacheEpoch, Generation: initial.Page.Generation, NextIndex: 2}
				send(0, b.kind, "two")
				send(1, a.kind, "three")
				send(2, b.kind, "four")
			}
			var replay chats.SendResult
			request["chat_id"] = id
			call("send", request, &replay)
			if replay.TurnID != last.TurnID {
				t.Fatal("retry changed receipt", replay, last)
			}
			ranges, err := db.ChatSessions(id)
			if err != nil || len(ranges) != 4 {
				t.Fatal(ranges, err)
			}
			for i, want := range []store.ChatID{alias, thread, alias, thread} {
				r := ranges[i]
				if r.Session != want || r.StartIndex != i/2*2 || i < 3 && (r.EndIndex == nil || *r.EndIndex != r.StartIndex+2) || i == 3 && r.EndIndex != nil {
					t.Fatalf("range %d: %+v", i, r)
				}
			}
			var live chatlive.Live
			call("subscribe", chats.SubscribeParams{ChatID: id, Have: &cursor, Limit: 20}, &live)
			if live.Reset || live.Page == nil || live.Page.ChatID != alias || live.Page.FirstIndex != 2 || live.Page.NextIndex != 11 {
				t.Fatalf("resume reset=%v page=%+v", live.Reset, live.Page)
			}
			var list chats.ListResult
			call("list", chats.ListParams{Limit: 20}, &list)
			if len(list.Chats) != 1 || list.Chats[0].Agent != string(b.kind) || list.Chats[0].ID != alias {
				t.Fatalf("drawer: %+v", list)
			}
			var outline chats.OutlineResult
			call("outline", chats.ChatParams{ChatID: alias}, &outline)
			if len(outline.Prompts) != 4 {
				t.Fatal(outline)
			}
			for i, p := range outline.Prompts {
				if p.Index != i*3 {
					t.Fatal(outline)
				}
			}
			var rows []chatwire.Message
			for end := 11; end > 0; {
				params := chats.MessagesParams{ChatID: id, Tail: end == 11, Limit: 3}
				if !params.Tail {
					params.BeforeIndex = &end
				}
				var page chatwire.Page
				call("messages", params, &page)
				if page.ChatID != alias || page.NextIndex != end || page.FirstIndex >= end || len(page.Events) != end-page.FirstIndex {
					t.Fatal(page)
				}
				rows = append(page.Events, rows...)
				end = page.FirstIndex
			}
			for i, prompt := range []string{"one", "two", "three", "four"} {
				if rows[3*i].Text != prompt || rows[3*i+1].Text != "reply "+prompt || i > 0 && (rows[3*i-1].Event == nil || rows[3*i-1].Event.Type != store.ChatEventSwitch) {
					t.Fatal(rows)
				}
				if i == 0 {
					continue
				}
				change := rows[3*i-1].Event.Switch
				if change == nil || change.From.Agent != ranges[i-1].Session.Kind() || change.To.Agent != ranges[i].Session.Kind() ||
					change.From.Model != []string{"", "", "model-two", "model-three"}[i] || change.To.Model != "model-"+prompt {
					t.Fatalf("switch %d: %+v", i, change)
				}
			}
			checkHistoryRoundTrip(t, ctx, h, thread, alias)
			if phase == "restart" {
				// Requests with and without an agent must both continue the last
				// Codex thread, even when addressed by the Claude alias.
				for _, prompt := range []string{"legacy", "same-agent"} {
					req := map[string]any{"chat_id": alias, "turn": map[string]any{"prompt": prompt}, "idempotency_key": prompt}
					if prompt == "same-agent" {
						req["agent"] = b.kind
						req["chat_id"] = id
					}
					var sent chats.SendResult
					call("send", req, &sent)
					testwait.For(t, "settled continuation", func() bool { return h.Config.Runner.ActiveChats() == 0 })
					h.ChatDeps.Sync.Once(ctx)
					var page chatwire.Page
					call("messages", chats.MessagesParams{ChatID: alias, Limit: 30}, &page)
					if page.AgentPosition != 3 || page.ActiveAgent != string(b.kind) || len(page.Events) < 2 || page.Events[len(page.Events)-2].Text != prompt {
						t.Fatal(page)
					}
					if got, err := db.CurrentSession(id); err != nil || got != thread {
						t.Fatal(got, err)
					}
				}
				if err := a.appendTurn("first", "outside"); err != nil {
					t.Fatal(err)
				}
				send(3, a.kind, "five")
				current, err := db.CurrentSession(id)
				if err != nil || current == alias || current.Kind() != a.kind {
					t.Fatal(current, err)
				}
				fresh := historyMCP(t, ctx, h, current)(map[string]any{"scope": "handoff"}, false)
				if strings.Contains(fresh, "your earlier turns") || strings.Contains(fresh, "(you)") || strings.Count(fresh, "] user\n")+strings.Count(fresh, "] switched from ") != 9 || !strings.Contains(fresh, "\n\n[0] user\none\n") || !strings.Contains(fresh, "] user\nsame-agent\n") {
					t.Fatalf("fresh: %s", fresh)
				}
				var page chatwire.Page
				call("messages", chats.MessagesParams{ChatID: alias, Limit: 30}, &page)
				if len(page.Events) != 18 || page.Events[16].Text != "five" {
					t.Fatal(page)
				}
			}
			call("unsubscribe", chats.UnsubscribeParams{ChatID: id}, &rpc.Ack{})
			if len(h.Config.Events.Members(emit.Room("chat:"+string(alias)))) != 0 {
				t.Fatal("subscription leaked")
			}
		}) {
			return
		}
	}
}

// An explicit agent is enough. The host resolves both the current agent
// and its range for clients that send no position.
func TestSendChangesAgent(t *testing.T) {
	for _, pair := range [][2]agent.Kind{
		{agent.KindAntigravity, agent.KindCodex},
		{agent.KindClaude, agent.KindGrok},
		{agent.KindGrok, agent.KindAntigravity},
	} {
		t.Run(string(pair[0])+"-to-"+string(pair[1]), func(t *testing.T) {
			testSendChangesAgent(t, pair[0], pair[1])
		})
	}
}

func testSendChangesAgent(t *testing.T, from, to agent.Kind) {
	origin := switchFiles{t.TempDir(), from}
	target := &threadFiles{switchFiles: switchFiles{t.TempDir(), to}, opened: func(context.Context) error { return nil }}
	if err := origin.appendTurn("initial", "one"); err != nil {
		t.Fatal(err)
	}
	h := testhost.New(t, func(cfg *hostpkg.Config) {
		build := cfg.Agents
		cfg.Agents = func(deps agent.Dependencies) (*agents.Registry, error) {
			r, err := build(deps)
			if err == nil {
				r.Adapters = []agent.Adapter{target}
				r.Sessions = []session.Provider{origin, target}
			}
			return r, err
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	h.ChatDeps.Sync.Once(ctx)
	call := switchLoopback(t, ctx, h)
	id := store.ChatID(agent.ChatID(origin.kind, "initial"))
	var result chats.SendResult
	call("send", map[string]any{"chat_id": id, "agent": target.kind, "turn": map[string]any{"prompt": "two"}}, &result)
	if result.TurnID == "" {
		t.Fatal("missing turn")
	}
	testwait.For(t, "settled send", func() bool { return h.Config.Runner.ActiveChats() == 0 })
	h.ChatDeps.Sync.Once(ctx)
	var page chatwire.Page
	call("messages", chats.MessagesParams{ChatID: id, Limit: 10}, &page)
	if page.ChatID != id || page.ActiveAgent != string(target.kind) || page.AgentPosition != 1 || len(page.Events) != 5 || page.Events[3].Text != "two" {
		t.Fatalf("handoff: %+v", page)
	}
}
