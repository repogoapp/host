package conformance_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agents"
	hostpkg "github.com/repogoapp/host/internal/host"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/rpc/chats"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/testhost"
	"github.com/repogoapp/host/internal/testwait"
)

// An agent forks its own chat to another agent: the copy knows the chat, runs
// within the caller's permissions, and the caller's chat gets nothing.
func TestAgentForksItsOwnChat(t *testing.T) {
	a := &heldAgent{switchFiles: switchFiles{t.TempDir(), agent.KindClaude}}
	b := &heldAgent{switchFiles: switchFiles{t.TempDir(), agent.KindCodex}}
	const own store.ChatID = "claude:caller"
	if err := a.appendTurn("caller", "hello"); err != nil {
		t.Fatal(err)
	}
	h := testhost.New(t, func(cfg *hostpkg.Config) {
		build := cfg.Agents
		cfg.Agents = func(d agent.Dependencies) (*agents.Registry, error) {
			reg, err := build(d)
			if err == nil {
				reg.Adapters, reg.Sessions = []agent.Adapter{a, b}, []session.Provider{a, b}
			}
			return reg, err
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	h.ChatDeps.Sync.Once(ctx)
	before, err := h.Config.Store.Info(own)
	if err != nil {
		t.Fatal(err)
	}

	by := rpc.Caller{Scope: rpc.ScopeLocal, Agent: &rpc.AgentCaller{ChatID: string(own), PermissionMode: string(agent.PermissionAutoAcceptEdits)}}
	raw, err := h.Router.Call(ctx, by, "chats.send",
		json.RawMessage(`{"target":{"chat_id":"claude:caller"},"agent":"codex","fork":true,"turn":{"prompt":"review this"}}`))
	if err != nil {
		t.Fatal(err)
	}
	var out chats.SendResult
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.ChatID == "" || out.ChatID == own || out.TurnID == "" || out.SendError != "" {
		t.Fatalf("answered %s", raw)
	}
	testwait.For(t, "settled turn", func() bool { return h.Config.Runner.ActiveChats() == 0 })
	h.ChatDeps.Sync.Once(ctx)

	b.mu.Lock()
	ran := b.last
	b.mu.Unlock()
	if ran.Prompt != "review this" || ran.Handoff == nil || !strings.Contains(ran.Handoff.Text+ran.Handoff.Lookup, "RepoGo") ||
		ran.Config.PermissionMode != agent.PermissionAutoAcceptEdits {
		t.Fatalf("the copy ran %+v", ran)
	}
	if now, err := h.Config.Store.CurrentSession(out.ChatID); err != nil || now.Kind() != agent.KindCodex {
		t.Fatalf("the copy is on %s: %v", now, err)
	}
	after, err := h.Config.Store.Info(own)
	if err != nil || after.UpdatedAt != before.UpdatedAt || a.last.Prompt != "" {
		t.Fatalf("the caller's chat changed: %+v, ran %+v, %v", after, a.last, err)
	}
	// Without fork it still can't message itself.
	if _, err := h.Router.Call(ctx, by, "chats.send", json.RawMessage(`{"chat_id":"claude:caller","turn":{"prompt":"hi"}}`)); err == nil {
		t.Fatal("an agent messaged its own chat")
	}
}
