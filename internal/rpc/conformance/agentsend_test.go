package conformance_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agents"
	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/errkind"
	hostpkg "github.com/repogoapp/host/internal/host"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/rpc/chats"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/testhost"
	"github.com/repogoapp/host/internal/testwait"
)

// heldAgent keeps the last turn it ran, and holds one that says "wait".
type heldAgent struct {
	switchFiles
	mu   sync.Mutex
	last agent.TurnRequest
	hold chan struct{}
}

func (a *heldAgent) Send(ctx context.Context, r agent.TurnRequest, io agent.TurnIO) (agent.Result, error) {
	a.mu.Lock()
	a.last = r
	a.mu.Unlock()
	if r.Prompt == "wait" {
		<-a.hold
	}
	return a.switchFiles.Send(ctx, r, io)
}

// An agent picks which agent answers a chat it messages, within its own permissions.
func TestAgentPicksAgent(t *testing.T) {
	a := &heldAgent{switchFiles: switchFiles{t.TempDir(), agent.KindClaude}, hold: make(chan struct{})}
	b := &heldAgent{switchFiles: switchFiles{t.TempDir(), agent.KindCodex}, hold: make(chan struct{})}
	const target, caller store.ChatID = "claude:first", "claude:caller"
	for _, name := range []string{"first", "caller"} {
		if err := a.appendTurn(name, "hello"); err != nil {
			t.Fatal(err)
		}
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
	from := func(change func(*rpc.AgentCaller)) rpc.Caller {
		by := rpc.AgentCaller{ChatID: string(caller), PermissionMode: string(agent.PermissionAutoAcceptEdits)}
		if change != nil {
			change(&by)
		}
		return rpc.Caller{Scope: rpc.ScopeLocal, Agent: &by}
	}
	send := func(c rpc.Caller, params string) error {
		t.Helper()
		raw, err := h.Router.Call(ctx, c, "chats.send", json.RawMessage(params))
		var out chats.SendResult
		if err == nil && (json.Unmarshal(raw, &out) != nil || out.TurnID == "") {
			t.Fatalf("no turn: %s", raw)
		}
		return err
	}
	settle := func() {
		t.Helper()
		testwait.For(t, "settled turn", func() bool { return h.Config.Runner.ActiveChats() == 0 })
		h.ChatDeps.Sync.Once(ctx)
	}
	current := func() agent.Kind {
		t.Helper()
		id, err := h.Config.Store.CurrentSession(target)
		if err != nil {
			t.Fatal(err)
		}
		return id.Kind()
	}

	for name, refused := range map[string]struct {
		by     rpc.Caller
		params string
	}{
		"outside app":        {from(func(c *rpc.AgentCaller) { c.App = "outside" }), `{"chat_id":"claude:first","agent":"codex","turn":{"prompt":"hi"}}`},
		"another host":       {from(func(c *rpc.AgentCaller) { c.HostID = "other" }), `{"chat_id":"claude:first","agent":"codex","turn":{"prompt":"hi"}}`},
		"plugin":             {rpc.Caller{Scope: rpc.ScopeLocal, Plugin: "test"}, `{"chat_id":"claude:first","agent":"codex","turn":{"prompt":"hi"}}`},
		"its own chat":       {from(nil), `{"chat_id":"claude:caller","agent":"codex","turn":{"prompt":"hi"}}`},
		"outside app forks":  {from(func(c *rpc.AgentCaller) { c.App = "outside" }), `{"chat_id":"claude:first","fork":true,"turn":{"prompt":"hi"}}`},
		"another host forks": {from(func(c *rpc.AgentCaller) { c.HostID = "other" }), `{"chat_id":"claude:first","fork":true,"turn":{"prompt":"hi"}}`},
		"plugin forks":       {rpc.Caller{Scope: rpc.ScopeLocal, Plugin: "test"}, `{"chat_id":"claude:first","fork":true,"turn":{"prompt":"hi"}}`},
		"broader fork":       {from(nil), `{"chat_id":"claude:first","agent":"codex","fork":true,"turn":{"prompt":"hi","config":{"permission_mode":"` + string(agent.PermissionFullAccess) + `"}}}`},
		"broader permission": {from(nil), `{"chat_id":"claude:first","agent":"codex","turn":{"prompt":"hi","config":{"permission_mode":"` + string(agent.PermissionFullAccess) + `"}}}`},
	} {
		if err := send(refused.by, refused.params); !errors.Is(err, rpc.ErrDenied) && !errors.Is(err, errkind.ErrUnavailable) {
			t.Errorf("%s: got %v, want refused", name, err)
		}
	}
	// Only the user copies a chat without a message, which nothing would cap.
	onPhone := from(nil)
	onPhone.Device = "phone"
	if err := send(onPhone, `{"chat_id":"claude:first","fork":true}`); !errors.Is(err, errkind.ErrInvalid) {
		t.Errorf("an agent's fork with no message: %v", err)
	}
	if err := send(from(nil), `{"chat_id":"claude:first","agent":"nobody","turn":{"prompt":"hi"}}`); err == nil || !strings.Contains(err.Error(), "nobody") {
		t.Errorf("unknown agent: %v", err)
	}
	if got := current(); got != agent.KindClaude {
		t.Fatalf("a refused pick switched the chat to %s", got)
	}

	if err := send(from(nil), `{"target":{"chat_id":"claude:first"},"agent":"codex","turn":{"prompt":"take over","config":{"permission_mode":"`+string(agent.PermissionAutoAcceptEdits)+`"}}}`); err != nil {
		t.Fatal(err)
	}
	settle()
	b.mu.Lock()
	ran := b.last
	b.mu.Unlock()
	if current() != agent.KindCodex || ran.Prompt != "take over" || ran.Handoff == nil || ran.Config.PermissionMode != agent.PermissionAutoAcceptEdits || ran.App != "" {
		t.Fatalf("on %s, ran %+v", current(), ran)
	}
	// Without a pick, the message goes to whoever has the chat now, with the
	// permission the chat has, though the sender's is broader.
	full := from(func(c *rpc.AgentCaller) { c.PermissionMode = string(agent.PermissionFullAccess) })
	if err := send(full, `{"chat_id":"claude:first","turn":{"prompt":"and then"}}`); err != nil {
		t.Fatal(err)
	}
	settle()
	b.mu.Lock()
	ran = b.last
	b.mu.Unlock()
	if ran.Prompt != "and then" || ran.SessionID != "another" || ran.Handoff != nil || ran.Config.PermissionMode != agent.PermissionAutoAcceptEdits {
		t.Fatalf("follow-up ran %+v", ran)
	}

	if err := send(from(nil), `{"chat_id":"claude:first","turn":{"prompt":"wait"}}`); err != nil {
		t.Fatal(err)
	}
	if err := send(from(nil), `{"chat_id":"claude:first","agent":"claude","steer":true,"turn":{"prompt":"back"}}`); !errors.Is(err, chatswitch.ErrBusy) {
		t.Errorf("busy chat: %v", err)
	}
	close(b.hold)
	settle()
	if current() != agent.KindCodex {
		t.Fatal("a busy chat was switched")
	}
}
