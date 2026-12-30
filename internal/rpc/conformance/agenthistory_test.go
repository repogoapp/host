package conformance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/mcp"
	"github.com/repogoapp/host/internal/repogomcp"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/testhost"
)

type historyTurn struct{ turn agent.RunningTurn }

func (s historyTurn) Running() (agent.RunningTurn, bool) { return s.turn, true }

func historyMCP(t *testing.T, ctx context.Context, h *testhost.Host, native store.ChatID) func(any, bool) string {
	t.Helper()
	server := h.Config.AgentTools
	session := historyTurn{agent.RunningTurn{Ctx: ctx, ChatID: string(native), TurnID: "example", Cwd: "/srv/demo"}}
	entry, release := server.Attach(session, agent.TurnRequest{Cwd: session.turn.Cwd}, "")
	t.Cleanup(release)
	post := func(url, auth string, body any) *http.Response {
		t.Helper()
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", auth)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	local := strings.TrimSuffix(entry.URL, repogomcp.Path) + "/v1/rpc/chats/events"
	denied := post(local, "Bearer "+testhost.Token, struct{}{})
	denied.Body.Close()
	if denied.StatusCode != http.StatusForbidden {
		t.Fatalf("ordinary loopback status %d", denied.StatusCode)
	}
	invoke := func(method string, params any) string {
		t.Helper()
		resp := post(entry.URL, entry.Headers[0].Value, map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		defer resp.Body.Close()
		var answer struct{ Result json.RawMessage }
		if err := json.NewDecoder(resp.Body).Decode(&answer); err != nil || len(answer.Result) == 0 {
			t.Fatalf("%s: %s %v", method, resp.Status, err)
		}
		return string(answer.Result)
	}
	if !strings.Contains(invoke("tools/list", struct{}{}), "chats_events") {
		t.Fatal("missing history tool")
	}
	return func(args any, fail bool) string {
		t.Helper()
		result := invoke("tools/call", map[string]any{"name": "chats_events", "arguments": args})
		var reply struct {
			IsError bool
			Content []struct{ Text string }
		}
		if err := json.Unmarshal([]byte(result), &reply); err != nil || reply.IsError != fail || len(reply.Content) != 1 {
			t.Fatalf("call: %s %v", result, err)
		}
		text := reply.Content[0].Text
		if !fail && (len(text) > 32<<10 || !strings.HasPrefix(text, "version: ") || strings.Contains(text, "internal")) {
			t.Fatalf("result: %s", text)
		}
		return text
	}
}

// historyVersion is what a page's later reads pass back.
func historyVersion(page string) string {
	first, _, _ := strings.Cut(page, "\n")
	return strings.TrimPrefix(first, "version: ")
}

func TestAgentHistoryAccess(t *testing.T) {
	h := testhost.New(t)
	for _, caller := range []rpc.Caller{
		{Scope: rpc.ScopeLocal}, {Scope: rpc.ScopeRemote}, {Scope: rpc.ScopeToken, Agent: &rpc.AgentCaller{ChatID: "a:b"}},
		{Scope: rpc.ScopeLocal, Plugin: "test", Agent: &rpc.AgentCaller{ChatID: "a:b"}},
		{Scope: rpc.ScopeLocal, Agent: &rpc.AgentCaller{App: "external", ChatID: "a:b"}},
		{Scope: rpc.ScopeLocal, Agent: &rpc.AgentCaller{HostID: "other", ChatID: "a:b"}},
	} {
		_, err := h.Router.Call(t.Context(), caller, "chats.events", nil)
		if !errors.Is(err, rpc.ErrDenied) && !errors.Is(err, errkind.ErrUnavailable) {
			t.Fatalf("unexpected access %v", err)
		}
	}
	examples, err := h.Router.Examples()
	if err != nil || examples["chats.events.json"] != nil {
		t.Fatal("unexpected client contract", err)
	}
	for _, def := range h.Router.ToolDefs() {
		if def.Method == "chats.events" {
			t.Fatal("listed for cards")
		}
	}
	if _, err := h.Listen(); err != nil {
		t.Fatal(err)
	}
	call := historyMCP(t, t.Context(), h, "claude:unknown")
	call(nil, true)
	if err := h.Config.MCP.SetEnabled(mcp.BuiltinID, "", false); err != nil {
		t.Fatal(err)
	}
	call(struct{}{}, true)
}

func checkHistoryRoundTrip(t *testing.T, ctx context.Context, h *testhost.Host, thread, alias store.ChatID) {
	t.Helper()
	call := historyMCP(t, ctx, h, thread)
	handoff := call(map[string]any{"scope": "handoff"}, false)
	if !strings.Contains(handoff, "your earlier turns: 3-4, ") || strings.Count(handoff, "\n[") != 2 || !strings.Contains(handoff, "\n[6] user\nthree\n") || strings.Contains(handoff, "(you)") {
		t.Fatalf("handoff %s", handoff)
	}
	all := call(map[string]any{"mode": "outline"}, false)
	if strings.Count(all, "] user\n") != 4 || strings.Count(all, " (you)\n") != 2 || strings.Count(all, "] switched from ") != 3 {
		t.Fatalf("all %s", all)
	}
	version := historyVersion(all)
	rows := call(map[string]any{"mode": "events", "version": version, "start": 3, "end": 7}, false)
	if strings.Count(rows, "\n[") != 5 || !strings.Contains(rows, "\nreply two\n\n[5] switched from ") || !strings.HasSuffix(rows, "\nreply three\n") {
		t.Fatal(rows)
	}
	for _, args := range []map[string]any{
		{"chat_id": alias}, {"host": "elsewhere"}, {"scope": "nonsense"}, {"mode": "events", "start": 0, "end": 1},
		{"mode": "events", "version": version, "start": 0, "end": 11}, {"mode": "events", "version": "stale", "start": 1, "end": 2},
	} {
		call(args, true)
	}
	historyMCP(t, ctx, h, alias)(struct{}{}, true)
}

func TestLookupSelection(t *testing.T) {
	h := testhost.New(t)
	for _, test := range []struct {
		enabled, attached bool
		app               string
		want              string
	}{
		{true, true, "", "lookup"}, {true, false, "", "inline"}, {true, true, "outside", "inline"}, {false, true, "", "inline"},
	} {
		if err := h.Config.MCP.SetEnabled(mcp.BuiltinID, "", test.enabled); err != nil {
			t.Fatal(err)
		}
		request := agent.TurnRequest{App: test.app, Handoff: &agent.Handoff{Lookup: "lookup", Text: "inline"}}
		request.SelectHandoff(h.Config.AgentTools, test.attached)
		if got := request.Handoff.Take(false); got != test.want {
			t.Fatalf("got %s want %s", got, test.want)
		}
	}
}

func TestAgentHistoryContinuation(t *testing.T) {
	h := testhost.New(t)
	if _, err := h.Listen(); err != nil {
		t.Fatal(err)
	}
	const native store.ChatID = "claude:pages"
	// The call and its failure straddle two large text rows.
	large := agent.Event{Kind: agent.EventText, Text: strings.Repeat("<", 16<<10)}
	entry := store.Entry{Meta: session.Meta{Agent: native.Kind(), ID: native.SessionID(), Cwd: h.Root, UpdatedAt: time.Now()}, Events: []agent.Event{
		{Kind: agent.EventToolCall, Tool: &agent.ToolCall{Name: "mcp__repogo__chats_events", CallID: "internal"}},
		large, large,
		{Kind: agent.EventToolResult, Tool: &agent.ToolCall{CallID: "internal", IsError: true}},
	}}
	if err := h.Config.Store.SyncBatch([]store.Entry{entry}); err != nil {
		t.Fatal(err)
	}
	call := historyMCP(t, t.Context(), h, native)
	version := historyVersion(call(map[string]any{"mode": "outline"}, false))
	first := call(map[string]any{"mode": "events", "version": version, "start": 0, "end": 3}, false)
	if !strings.Contains(first, "\ncontinue: start 2\n") || !strings.Contains(first, "\n[0] claude (you): RepoGo history (result not on this page)\n") || strings.Count(first, "\n[") != 2 {
		t.Fatalf("first page: %.300s", first)
	}
	last := call(map[string]any{"mode": "events", "version": version, "start": 2, "end": 3}, false)
	if strings.Contains(last, "\ncontinue: ") || !strings.HasSuffix(last, "\n[3] claude (you): Result of an earlier call (failed)\n") || strings.Count(last, "\n[") != 2 {
		t.Fatalf("last page: %.300s", last)
	}
}
