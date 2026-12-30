package chats_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chat"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/rpc/chats"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/testhost"
)

// Family-level tests: the testhost's services behind the chats family, with
// one chat cached. Chat behaviour itself is tested in internal/chat.
func newRouter(t *testing.T) (*rpc.Router, string) {
	t.Helper()
	r, th := newRouterHost(t)
	return r, string(th.Devices.Identity().ID)
}

// modelLabel stands in for the catalog: a turn that names no model runs on "Default".
func modelLabel(_ agent.Kind, id string) string { return cmp.Or(id, "Default") }

func newRouterHost(t *testing.T) (*rpc.Router, *testhost.Host) {
	t.Helper()
	th := testhost.New(t)
	if err := th.Config.Store.Sync(session.Meta{
		Agent: agent.KindClaude, ID: "sess-1", Title: "demo", Cwd: "/tmp/project",
		UpdatedAt: time.UnixMilli(1000), SizeBytes: 1,
	}, []agent.Event{{Kind: agent.EventText, Text: "hi"}}); err != nil {
		t.Fatal(err)
	}
	r := rpc.New(slog.New(slog.DiscardHandler))
	chats.Register(r, chats.Deps{Chats: th.Config.Chats, Live: th.Config.Live, ModelLabel: modelLabel})
	return r, th
}

func call(t *testing.T, r *rpc.Router, method string, params any) (json.RawMessage, error) {
	t.Helper()
	b, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	return r.Call(context.Background(), rpc.Caller{Device: "caller", Scope: rpc.ScopeRemote}, method, b)
}

// A client mistake is invalid params and a chat the cache lacks is not found,
// never an internal error: it is routine on a cache we are free to delete.
func TestSendErrorsReachTheWireByKind(t *testing.T) {
	r, _ := newRouter(t)
	if _, err := call(t, r, "chats.send", map[string]any{"chat_id": "claude:sess-1", "turn": map[string]any{"prompt": "   "}}); !errors.Is(err, rpc.ErrInvalidParams) {
		t.Errorf("empty prompt: %v, want invalid params", err)
	}
	if _, err := call(t, r, "chats.send", map[string]any{"chat_id": "claude:nope", "turn": map[string]any{"prompt": "hello"}}); !errors.Is(err, rpc.ErrNotFound) {
		t.Errorf("unknown chat: %v, want not found", err)
	}
}

// The host stamps which machine a chat lives on. Without it a client with two
// hosts paired cannot tell two chats at the same path apart.
func TestListStampsTheHostOnEveryRow(t *testing.T) {
	r, host := newRouter(t)
	out, err := call(t, r, "chats.list", map[string]any{"limit": 10, "search": "  demo "})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var got struct {
		Chats []struct {
			HostID string `json:"host_id"`
		} `json:"chats"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Chats) != 1 {
		t.Fatalf("got %d chats, want 1", len(got.Chats))
	}
	if got.Chats[0].HostID != host {
		t.Errorf("row host id = %q, want %s", got.Chats[0].HostID, host)
	}
}

func TestResolveAnswersTheResolvedRow(t *testing.T) {
	r, _ := newRouter(t)
	raw, err := call(t, r, "chats.resolve", map[string]any{"chat_id": "claude:sess-1", "resolved": true})
	if err != nil {
		t.Fatal(err)
	}
	var res struct {
		Chat struct {
			ResolvedAt *int64 `json:"resolved_at"`
		} `json:"chat"`
	}
	if json.Unmarshal(raw, &res) != nil || res.Chat.ResolvedAt == nil {
		t.Fatalf("resolve reply = %s", raw)
	}
}

// The page a chat opens on says whether a turn runs, so the phone pins the
// prompt on its first frame; an older page never says so.
func TestTailPageSaysWhetherATurnRuns(t *testing.T) {
	r, th := newRouterHost(t)
	turnLive := func(params map[string]any) bool {
		t.Helper()
		raw, err := call(t, r, "chats.messages", params)
		if err != nil {
			t.Fatal(err)
		}
		var page struct {
			TurnLive bool `json:"turn_live"`
		}
		if err := json.Unmarshal(raw, &page); err != nil {
			t.Fatal(err)
		}
		return page.TurnLive
	}
	tail := map[string]any{"chat_id": "claude:sess-1", "limit": 50, "tail": true}
	if turnLive(tail) {
		t.Error("idle chat's tail page says a turn runs")
	}
	if err := th.Config.Store.SetStatus("claude:sess-1", "/tmp/project", agent.ChatWorking, time.Now(), store.TurnObservation{}); err != nil {
		t.Fatal(err)
	}
	if !turnLive(tail) {
		t.Error("working chat's tail page doesn't say a turn runs")
	}
	if turnLive(map[string]any{"chat_id": "claude:sess-1", "limit": 50, "since_index": 0}) {
		t.Error("a non-tail page says a turn runs")
	}
}

// A pin comes back on the row, so every device's list moves it at once.
func TestPinAnswersThePinnedRow(t *testing.T) {
	r, _ := newRouter(t)
	raw, err := call(t, r, "chats.pin", map[string]any{"chat_id": "claude:sess-1", "pinned": true})
	if err != nil {
		t.Fatal(err)
	}
	var res struct {
		Chat struct {
			PinnedAt *int64 `json:"pinned_at"`
		} `json:"chat"`
	}
	if json.Unmarshal(raw, &res) != nil || res.Chat.PinnedAt == nil {
		t.Fatalf("pin reply = %s", raw)
	}
}

// A title with nothing in it is the client's mistake.
func TestUpdateRefusesAnEmptyTitle(t *testing.T) {
	r, _ := newRouter(t)
	if _, err := call(t, r, "chats.update", map[string]any{"chat_id": "claude:sess-1", "title": "  "}); !errors.Is(err, rpc.ErrInvalidParams) {
		t.Errorf("empty title: %v, want invalid params", err)
	}
}

// An update that sets nothing changes nothing and answers the row.
func TestUpdateWithNoFieldsAnswersTheRow(t *testing.T) {
	r, _ := newRouter(t)
	raw, err := call(t, r, "chats.update", map[string]any{"chat_id": "claude:sess-1"})
	if err != nil {
		t.Fatal(err)
	}
	var res struct {
		Chat struct {
			Title string `json:"title"`
		} `json:"chat"`
	}
	if json.Unmarshal(raw, &res) != nil || res.Chat.Title != "demo" {
		t.Fatalf("update reply = %s", raw)
	}
}

// sender records the turns it is handed and answers waits with wait.
type sender struct {
	last agent.TurnRequest
	wait agent.TurnStatus
	fork func(agent.ForkRequest) (string, error)
}

func (s *sender) Send(req agent.TurnRequest) (agent.TurnStatus, error) {
	s.last = req
	return agent.TurnStatus{TurnID: "turn-1", State: agent.StateRunning, Agent: req.Agent, Model: req.Config.Model}, nil
}

func (s *sender) Fork(_ context.Context, _ agent.Kind, req agent.ForkRequest) (string, error) {
	return s.fork(req)
}

func (s *sender) AnswerOnce(context.Context, agent.Kind, string, string) (string, error) {
	return "", agent.ErrNotFound
}

func (s *sender) Steer(req agent.TurnRequest) (agent.TurnStatus, bool, error) {
	st, err := s.Send(req)
	return st, false, err
}

func (*sender) StopChat(string) error                          { return agent.ErrNotFound }
func (*sender) DeleteChat(_ string, remove func() error) error { return remove() }
func (*sender) List() []agent.TurnStatus                       { return nil }
func (s *sender) Wait(context.Context, string) (agent.TurnStatus, string, error) {
	return s.wait, "Looks good.", nil
}

func recordingRouter(t *testing.T) (*rpc.Router, *sender, string) {
	t.Helper()
	th := testhost.New(t)
	d := th.ChatDeps
	rec := &sender{}
	d.Sender = rec
	svc, err := chat.New(d)
	if err != nil {
		t.Fatal(err)
	}
	r := rpc.New(slog.New(slog.DiscardHandler))
	chats.Register(r, chats.Deps{Chats: svc, Live: th.Config.Live, ModelLabel: modelLabel})
	return r, rec, th.Root
}

// An agent's start runs under its chat unless it asks for a chat of the
// user's own; a device's never has a parent, whatever it sends.
func TestStartFromAnAgentMakesAChild(t *testing.T) {
	r, rec, root := recordingRouter(t)
	agentCaller := rpc.Caller{Device: "phone", Scope: rpc.ScopeLocal, Agent: &rpc.AgentCaller{ChatID: "claude:parent"}}
	start := func(c rpc.Caller, child any) string {
		t.Helper()
		params := map[string]any{"cwd": root, "agent": "codex", "turn": map[string]any{"prompt": "review this"}}
		if child != nil {
			params["child"] = child
		}
		b, _ := json.Marshal(params)
		if _, err := r.Call(context.Background(), c, "chats.start", b); err != nil {
			t.Fatal(err)
		}
		return rec.last.Parent
	}
	if got := start(agentCaller, nil); got != "claude:parent" {
		t.Errorf("an agent's start has parent %q, want claude:parent", got)
	}
	if got := start(agentCaller, false); got != "" {
		t.Errorf("child false has parent %q, want none", got)
	}
	if got := start(rpc.Caller{Device: "phone", Scope: rpc.ScopeRemote}, true); got != "" {
		t.Errorf("a device's start has parent %q, want none", got)
	}
}

// chats.send starts a chat when its target is a folder, exactly as
// chats.start does, and refuses a target that could mean two things.
func TestSendToAFolderStartsAChat(t *testing.T) {
	r, rec, root := recordingRouter(t)
	by := rpc.Caller{Device: "phone", Scope: rpc.ScopeLocal, Agent: &rpc.AgentCaller{ChatID: "claude:parent"}}
	turn := map[string]any{"prompt": "review this"}
	send := func(params map[string]any) (chats.SendResult, error) {
		t.Helper()
		params["turn"] = turn
		b, _ := json.Marshal(params)
		out, err := r.Call(context.Background(), by, "chats.send", b)
		var got chats.SendResult
		if err == nil {
			err = json.Unmarshal(out, &got)
		}
		return got, err
	}
	for parent, target := range map[string]map[string]any{
		"claude:parent": {"cwd": root, "title": "Review"},
		"":              {"cwd": root, "title": "Review", "child": false},
	} {
		got, err := send(map[string]any{"target": target, "agent": "codex"})
		if err != nil || got.TurnID != "turn-1" || got.Agent != agent.KindCodex || got.ModelLabel != "Default" {
			t.Fatalf("answered %+v, %v", got, err)
		}
		if last := rec.last; last.Parent != parent || last.Agent != agent.KindCodex || last.Title != "Review" || last.Cwd == "" || last.SessionID != "" {
			t.Fatalf("started %+v", last)
		}
	}
	rec.last = agent.TurnRequest{}
	for name, params := range map[string]map[string]any{
		"nothing":            {},
		"an empty target":    {"target": map[string]any{}, "agent": "codex"},
		"both":               {"target": map[string]any{"cwd": root, "chat_id": "claude:s2"}, "agent": "codex"},
		"a chat outside too": {"chat_id": "claude:s2", "target": map[string]any{"cwd": root}, "agent": "codex"},
		"no agent":           {"target": map[string]any{"cwd": root}},
		"steering nothing":   {"target": map[string]any{"cwd": root}, "agent": "codex", "steer": true},
		"naming a chat":      {"target": map[string]any{"chat_id": "claude:s2", "title": "Review"}},
	} {
		if _, err := send(params); !errors.Is(err, errkind.ErrInvalid) {
			t.Errorf("%s: %v, want invalid", name, err)
		}
	}
	if rec.last.Prompt != "" {
		t.Fatalf("a refused target ran %+v", rec.last)
	}
	if _, err := send(map[string]any{"target": map[string]any{"chat_id": "claude:parent"}}); !errors.Is(err, errkind.ErrDenied) {
		t.Errorf("its own chat as a target: %v", err)
	}
}

// An agent can't message or stop the chat its turn runs in, and nothing is
// sent; another chat, or the same ID from another host's agent, isn't its own.
func TestAnAgentCantMessageOrStopItsOwnChat(t *testing.T) {
	r, rec, _ := recordingRouter(t)
	self := rpc.Caller{Scope: rpc.ScopeLocal, Agent: &rpc.AgentCaller{ChatID: "claude:s1"}}
	for _, method := range []string{"chats.send", "chats.stop"} {
		b, _ := json.Marshal(map[string]any{"chat_id": "claude:s1", "turn": map[string]any{"prompt": "hi"}})
		if _, err := r.Call(context.Background(), self, method, b); !errors.Is(err, errkind.ErrDenied) || !strings.Contains(err.Error(), "this chat") {
			t.Fatalf("%s to its own chat: err %v, want denied", method, err)
		}
	}
	if rec.last.Prompt != "" {
		t.Fatalf("sent %+v to its own chat", rec.last)
	}
	// No chats are cached here, so these may answer not found: never "this chat".
	other, _ := json.Marshal(map[string]any{"chat_id": "claude:s2", "turn": map[string]any{"prompt": "hi"}})
	if _, err := r.Call(context.Background(), self, "chats.send", other); err != nil && strings.Contains(err.Error(), "this chat") {
		t.Fatalf("another chat read as the caller's own: %v", err)
	}
	remote := rpc.Caller{Scope: rpc.ScopeLocal, Agent: &rpc.AgentCaller{ChatID: "claude:s1", HostID: "H-OTHER"}}
	same, _ := json.Marshal(map[string]any{"chat_id": "claude:s1"})
	if _, err := r.Call(context.Background(), remote, "chats.stop", same); err != nil && strings.Contains(err.Error(), "this chat") {
		t.Fatalf("another host's chat ID read as the caller's own: %v", err)
	}
}

// A start answers with the agent and the model it runs on, the agent's default
// when it named none.
func TestStartNamesItsAgentAndModel(t *testing.T) {
	r, _, root := recordingRouter(t)
	for model, want := range map[string]string{"haiku": "haiku", "": "Default"} {
		out, err := call(t, r, "chats.start", map[string]any{
			"cwd": root, "agent": "claude", "turn": map[string]any{"prompt": "hi", "config": map[string]any{"model": model}},
		})
		if err != nil {
			t.Fatal(err)
		}
		var got chats.StartResult
		if err := json.Unmarshal(out, &got); err != nil {
			t.Fatal(err)
		}
		if got.TurnID != "turn-1" || got.Agent != agent.KindClaude || got.ModelLabel != want {
			t.Errorf("model %q: %+v", model, got)
		}
	}
}

// chats.wait names the chat only once the agent has, and carries its answer.
func TestWaitNamesTheChatOnceItHasAnID(t *testing.T) {
	r, rec, _ := recordingRouter(t)
	rec.wait = agent.TurnStatus{TurnID: "turn-1", ChatID: "6f1c2a", State: agent.StateRunning}
	out, err := call(t, r, "chats.wait", map[string]any{"turn_id": "turn-1"})
	if err != nil {
		t.Fatal(err)
	}
	var got chats.WaitResult
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got.ChatID != "" || got.Reply != "Looks good." {
		t.Fatalf("before the id: %+v", got)
	}
	rec.wait = agent.TurnStatus{TurnID: "turn-1", ChatID: "codex:abc", State: agent.StateDone, Agent: agent.KindCodex, Model: "astra"}
	out, err = call(t, r, "chats.wait", map[string]any{"turn_id": "turn-1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got.ChatID != "codex:abc" || got.State != agent.StateDone || got.Agent != agent.KindCodex || got.ModelLabel != "astra" {
		t.Fatalf("after the id: %+v", got)
	}
}
