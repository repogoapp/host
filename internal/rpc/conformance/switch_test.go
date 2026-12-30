package conformance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agents"
	"github.com/repogoapp/host/internal/agents/claude"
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

type previousFile string

func (previousFile) Kind() agent.Kind { return agent.KindCodex }
func (f previousFile) List() ([]session.Meta, error) {
	st, err := os.Stat(string(f))
	if err != nil {
		return nil, err
	}
	return []session.Meta{{Agent: f.Kind(), ID: "first", Cwd: "/srv/demo", Path: string(f), SizeBytes: st.Size(), UpdatedAt: st.ModTime()}}, nil
}
func (previousFile) ParseLine(line []byte) ([]agent.Event, string) {
	return []agent.Event{{Kind: agent.EventUserMessage, Text: strings.TrimSpace(string(line))}}, ""
}

type askingDestination struct {
	dir   string
	count atomic.Int32
	tools agent.Tools
}

func (*askingDestination) Kind() agent.Kind { return agent.KindClaude }
func (*askingDestination) Available() error { return nil }
func (a *askingDestination) Send(ctx context.Context, req agent.TurnRequest, io agent.TurnIO) (agent.Result, error) {
	if req.SessionID != "" {
		return agent.Result{}, errors.New("unexpected resume")
	}
	req.SessionID = "e03d6056-d27e-4f21-9ef1-21b67190cfc0"
	if err := io.Session(req.SessionID, ""); err != nil {
		return agent.Result{}, err
	}
	req.SelectHandoff(a.tools, true)
	if req.Handoff == nil || !strings.Contains(req.Handoff.Take(false), `chats_events with {"mode":"outline","scope":"handoff"}`) {
		return agent.Result{}, errors.New("missing lookup prompt")
	}
	a.count.Add(1)
	body := fmt.Sprintf(`{"type":"user","sessionId":%q,"cwd":%q,"message":{"role":"user","content":%q}}`, req.SessionID, req.Cwd, req.Prompt)
	if err := os.WriteFile(filepath.Join(a.dir, req.SessionID+".jsonl"), []byte(body+"\n"), 0600); err != nil {
		return agent.Result{}, err
	}
	io.Emit(agent.Event{Kind: agent.EventText, Text: "checking"})
	_, err := io.Ask(ctx, agent.Approval{CallID: "call-1", Title: "Read file?"})
	return agent.Result{SessionID: req.SessionID}, err
}

func TestSwitchAgentLoopback(t *testing.T) {
	root := t.TempDir()
	old := previousFile(filepath.Join(root, "original"))
	if err := os.WriteFile(string(old), []byte("before\n"), 0600); err != nil {
		t.Fatal(err)
	}
	dest := &askingDestination{dir: filepath.Join(root, "projects", "-srv-demo")}
	if err := os.MkdirAll(dest.dir, 0700); err != nil {
		t.Fatal(err)
	}
	h := testhost.New(t, func(cfg *hostpkg.Config) {
		build := cfg.Agents
		cfg.Agents = func(d agent.Dependencies) (*agents.Registry, error) {
			reg, err := build(d)
			if err == nil {
				dest.tools = d.Tools
				reg.Adapters = []agent.Adapter{dest}
				reg.Sessions = []session.Provider{old, claude.NewSessions(root)}
			}
			return reg, err
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	call := switchLoopback(t, ctx, h)
	const alias store.ChatID = "codex:first"
	h.ChatDeps.Sync.Once(ctx)
	id, err := h.Config.Store.ResolveChatID(alias)
	if err != nil {
		t.Fatal(err)
	}
	var initial chatlive.Live
	call("subscribe", chats.SubscribeParams{ChatID: alias, Tail: true, Limit: 20}, &initial)
	if initial.Page == nil || initial.Page.NextIndex != 1 {
		t.Fatalf("initial: %+v", initial)
	}
	request := map[string]any{"chat_id": id, "agent": dest.Kind(), "turn": map[string]any{"prompt": "continue"}, "idempotency_key": "once"}
	var got, replay chats.SendResult
	call("send", request, &got)
	if got.TurnID == "" {
		t.Fatal(got)
	}
	defer h.Config.Runner.Stop(got.TurnID)
	request["chat_id"] = alias
	call("send", request, &replay)
	if replay.TurnID != got.TurnID {
		t.Fatal("retry changed turn")
	}
	room := emit.Room("chat:" + string(alias))
	self := h.Devices.Identity().ID
	testwait.For(t, "new approval and stream", func() bool {
		snap := h.Config.Events.Join(self, room)
		a, _ := snap.State[chatlive.Approval{}.StateKey()].(chatlive.Approval)
		s, _ := snap.State[chatlive.Streaming{}.StateKey()].(chatlive.Streaming)
		return a.TurnID == got.TurnID && s.TurnID == got.TurnID && s.Text == "checking"
	})
	read := historyMCP(t, ctx, h, store.ChatID(agent.ChatID(dest.Kind(), "e03d6056-d27e-4f21-9ef1-21b67190cfc0")))
	missed := read(map[string]any{"scope": "handoff"}, false)
	if strings.Count(missed, "\n[") != 1 || !strings.HasSuffix(missed, "] user\nbefore\n") || strings.Contains(missed, "your earlier turns") {
		t.Fatal(missed)
	}
	if err := h.Config.Runner.Respond("old-turn", "call-1", json.RawMessage("false")); !errors.Is(err, agent.ErrNotFound) {
		t.Fatal("old callback answered new approval")
	}
	if err := os.WriteFile(string(old), []byte("before\nterminal only\n"), 0600); err != nil {
		t.Fatal(err)
	}
	h.ChatDeps.Sync.Once(ctx)
	var resumed chatlive.Live
	call("subscribe", chats.SubscribeParams{ChatID: id, Limit: 20, Have: &store.ChatCursor{CacheEpoch: initial.Page.CacheEpoch, Generation: initial.Page.Generation, NextIndex: 1}}, &resumed)
	if resumed.Reset || resumed.Page == nil || len(resumed.Page.Events) != 2 || resumed.Approval == nil || resumed.Approval.TurnID != got.TurnID || resumed.Streaming == nil || resumed.Streaming.Text != "checking" {
		t.Fatalf("resume: %+v page %+v", resumed, resumed.Page)
	}
	var page chatwire.Page
	call("messages", chats.MessagesParams{ChatID: alias, Limit: 20}, &page)
	if len(page.Events) != 3 || page.Events[1].Event == nil || page.Events[1].Event.Type != store.ChatEventSwitch || page.Events[2].Text != "continue" {
		t.Fatalf("history %+v", page)
	}
	var outline chats.OutlineResult
	call("outline", chats.ChatParams{ChatID: id}, &outline)
	if len(outline.Prompts) != 2 || outline.Prompts[1].Index != 2 || outline.Generation != page.Generation {
		t.Fatalf("outline %+v", outline)
	}
	if err := h.Config.Runner.Respond(got.TurnID, "call-1", json.RawMessage("true")); err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "settled switch", func() bool { return h.Config.Runner.ActiveChats() == 0 })
	call("unsubscribe", chats.UnsubscribeParams{ChatID: id}, &rpc.Ack{})
	if len(h.Config.Events.Members(room)) != 0 || dest.count.Load() != 1 {
		t.Fatal("left a subscription or repeated dispatch")
	}
}

func switchLoopback(t *testing.T, ctx context.Context, h *testhost.Host) func(string, any, any) {
	t.Helper()
	if _, err := h.Router.Call(ctx, rpc.Caller{Scope: rpc.ScopeRemote}, "chats.send", json.RawMessage(`{"agent":"codex"}`)); !errors.Is(err, rpc.ErrDenied) {
		t.Fatalf("agent pick without a device: %v", err)
	}
	addr, err := h.Listen()
	if err != nil {
		t.Fatal(err)
	}
	return func(name string, in, out any) {
		t.Helper()
		data, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr.String()+"/v1/rpc/chats/"+name, bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+testhost.Token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			var problem any
			_ = json.NewDecoder(resp.Body).Decode(&problem)
			t.Fatalf("%s: %s %v", name, resp.Status, problem)
		}
		if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
			t.Fatal(err)
		}
	}
}
