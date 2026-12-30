package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/testwait"
)

func TestMain(m *testing.M) {
	if os.Getenv("REPOGO_FAKE_ACP") == "1" {
		fakeAgent()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type frame struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
}

// fakeAgent answers like an ACP agent over stdio, choosing what a prompt does
// from its text. REPOGO_FAKE_ACP_LOAD=1 makes it able to reopen sessions,
// and REPOGO_FAKE_ACP_FORK=1 to fork them.
func fakeAgent() {
	out := json.NewEncoder(os.Stdout)
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 64<<10), 1<<20)
	send := func(v any) { _ = out.Encode(v) }
	reply := func(id json.RawMessage, result any) {
		send(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
	}
	// session is the one the prompt being answered names. With
	// REPOGO_FAKE_ACP_MODELS=1 each session offers a model option.
	// With REPOGO_FAKE_ACP_MODES=1 each offers a mode option too, and with
	// REPOGO_FAKE_ACP_SESSION_MODES=1 the same modes as ACP session modes.
	session, sessions := "", 0
	models, modes := map[string]string{}, map[string]string{}
	options := func(id string) []any {
		var out []any
		if os.Getenv("REPOGO_FAKE_ACP_MODELS") == "1" {
			out = append(out, map[string]any{"id": "model", "name": "Model", "category": "model", "type": "select",
				"currentValue": models[id], "options": []any{
					map[string]string{"value": "fast", "name": "Fast"},
					map[string]any{"group": "more", "name": "More", "options": []any{map[string]string{"value": "smart", "name": "Smart"}}},
				}})
		}
		if os.Getenv("REPOGO_FAKE_ACP_MODES") == "1" {
			out = append(out, map[string]any{"id": "mode", "name": "Mode", "category": "mode", "type": "select",
				"currentValue": modes[id], "options": []any{
					map[string]string{"value": "default", "name": "Default"}, map[string]string{"value": "plan", "name": "Plan"},
				}})
		}
		return out
	}
	update := func(u map[string]any) {
		send(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": session, "update": u}})
	}
	chunk := func(text string) {
		update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": text}})
	}
	// next reads until the host's reply to id, or a notification named method.
	next := func(id, method string) frame {
		for in.Scan() {
			var f frame
			if json.Unmarshal(in.Bytes(), &f) == nil && ((id != "" && string(f.ID) == id && f.Method == "") || (method != "" && f.Method == method)) {
				return f
			}
		}
		os.Exit(13)
		return frame{}
	}
	for in.Scan() {
		var f frame
		if json.Unmarshal(in.Bytes(), &f) != nil {
			continue
		}
		switch f.Method {
		case "initialize":
			caps := map[string]any{"loadSession": os.Getenv("REPOGO_FAKE_ACP_LOAD") == "1"}
			if os.Getenv("REPOGO_FAKE_ACP_FORK") == "1" {
				caps["sessionCapabilities"] = map[string]any{"fork": map[string]any{}}
			}
			reply(f.ID, map[string]any{"protocolVersion": 1, "agentCapabilities": caps, "_meta": map[string]any{"window": 200}})
		case "session/fork":
			var p sessionParams
			_ = json.Unmarshal(f.Params, &p)
			id := "fork-of-" + p.SessionID
			models[id], modes[id] = "fast", "default"
			reply(f.ID, map[string]any{"sessionId": id, "configOptions": options(id)})
		case "session/new":
			sessions++
			id := fmt.Sprintf("s%d", sessions)
			models[id], modes[id] = "fast", "default"
			result := map[string]any{"sessionId": id, "configOptions": options(id)}
			// "unlisted" takes session/set_mode without listing its modes, as grok does.
			if os.Getenv("REPOGO_FAKE_ACP_SESSION_MODES") == "1" {
				result["modes"] = map[string]any{"currentModeId": "default", "availableModes": []any{
					map[string]string{"id": "default", "name": "Default"}, map[string]string{"id": "plan", "name": "Plan"},
				}}
			}
			reply(f.ID, result)
		case "session/set_mode":
			var p setModeParams
			_ = json.Unmarshal(f.Params, &p)
			modes[p.SessionID] = p.ModeID
			reply(f.ID, map[string]any{})
		case "session/set_config_option":
			var p setConfigParams
			_ = json.Unmarshal(f.Params, &p)
			if p.ConfigID == "mode" {
				modes[p.SessionID] = p.Value
			} else {
				models[p.SessionID] = p.Value
			}
			reply(f.ID, map[string]any{"configOptions": options(p.SessionID)})
		case "session/load":
			var p sessionParams
			_ = json.Unmarshal(f.Params, &p)
			session = p.SessionID
			chunk("replayed history")
			reply(f.ID, map[string]any{})
		case "session/prompt":
			var p promptParams
			_ = json.Unmarshal(f.Params, &p)
			session = p.SessionID
			full := p.Prompt[0].Text
			if len(p.Prompt) == 2 && strings.TrimSpace(full) == "private-note" && p.Prompt[1].Text == "handoff-check" {
				full = "hello"
			}
			// A restarted session's prompt leads with the conversation so far;
			// the command is its last paragraph, and an unknown one echoes it all.
			text := full[strings.LastIndex(full, "\n\n")+1:]
			text = strings.TrimSpace(text)
			// Like eve, it logs to stdout between protocol lines.
			_, _ = os.Stdout.WriteString("fake: thinking\n")
			switch {
			case text == "hello":
				update(map[string]any{"sessionUpdate": "session_info_update", "title": "Greeting"})
				chunk("Hel")
				chunk("lo")
				update(map[string]any{"sessionUpdate": "usage_update", "used": 10, "size": 100})
			case text == "tool":
				update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "t1", "title": "Roll dice", "kind": "execute", "status": "pending"})
				send(map[string]any{"jsonrpc": "2.0", "id": 900, "method": "session/request_permission", "params": map[string]any{
					"sessionId": session, "toolCall": map[string]any{"toolCallId": "t1", "rawInput": map[string]any{"count": 2}},
					"options": []any{
						map[string]string{"optionId": "yes", "name": "Allow", "kind": "allow_once"},
						map[string]string{"optionId": "no", "name": "Deny", "kind": "reject_once"},
					}}})
				answer := next("900", "")
				var r permissionResult
				_ = json.Unmarshal(answer.Result, &r)
				if r.Outcome.OptionID == "yes" {
					update(map[string]any{"sessionUpdate": "tool_call_update", "toolCallId": "t1", "status": "completed",
						"content": []any{map[string]any{"type": "content", "content": map[string]any{"type": "text", "text": "4"}}}})
				}
				chunk("rolled")
			case text == "question" || text == "free text":
				update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "ask1", "title": "Ask question", "status": "pending", "rawInput": map[string]any{"question": "Which fruit?"}})
				field := map[string]any{"type": "string", "title": "Which fruit?", "oneOf": []any{
					map[string]string{"const": "a", "title": "Apple"}, map[string]string{"const": "b", "title": "Banana"}}}
				if text == "free text" {
					field = map[string]any{"type": "string", "title": "Name a fruit", "minLength": 1}
				}
				send(map[string]any{"jsonrpc": "2.0", "id": 901, "method": "elicitation/create", "params": map[string]any{
					"mode": "form", "sessionId": session, "message": "A question", "requestedSchema": map[string]any{
						"type": "object", "properties": map[string]any{"answer": field}, "required": []string{"answer"}}}})
				var r elicitResult
				_ = json.Unmarshal(next("901", "").Result, &r)
				chunk(fmt.Sprintf("%s %v", r.Action, r.Content["answer"]))
			case text == "grok question":
				update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "ask2", "title": "Ask", "status": "pending"})
				send(map[string]any{"jsonrpc": "2.0", "id": 902, "method": "_x.ai/ask_user_question", "params": map[string]any{
					"sessionId": session, "toolCallId": "ask2", "mode": "default", "questions": []any{
						map[string]any{"question": "Which fruit?", "options": []any{
							map[string]string{"label": "Apple"}, map[string]string{"label": "Banana", "description": "Yellow"}}, "multiSelect": nil},
						map[string]any{"question": "Which colours?", "options": []any{
							map[string]string{"label": "Red"}, map[string]string{"label": "Blue"}}, "multiSelect": true},
					}}})
				var r grokAskResult
				_ = json.Unmarshal(next("902", "").Result, &r)
				chunk(fmt.Sprintf("%s %s / %s", r.Outcome, r.Answers["Which fruit?"], r.Answers["Which colours?"]))
			case text == "grok plan":
				update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": "plan1", "title": "Exit plan mode", "status": "pending"})
				send(map[string]any{"jsonrpc": "2.0", "id": 903, "method": "_x.ai/exit_plan_mode", "params": map[string]any{
					"sessionId": session, "toolCallId": "plan1", "planContent": "- Write hello.txt"}})
				var r grokExitPlanResult
				_ = json.Unmarshal(next("903", "").Result, &r)
				chunk(r.Outcome)
			case text == "thoughts":
				think := func(text string) {
					update(map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": text}})
				}
				call := func(id, title string) {
					update(map[string]any{"sessionUpdate": "tool_call", "toolCallId": id, "title": title, "status": "completed", "rawInput": map[string]any{"n": 1}})
				}
				think("before text")
				chunk("Looking.")
				think("before ")
				think("a call")
				call("c1", "look")
				think("after a call")
				chunk("Found.")
				think("before a list")
				call("c2", "list")
				chunk("Done.")
				think("at the end")
			case text == "tokens":
				reply(f.ID, map[string]any{"stopReason": "end_turn", "_meta": map[string]any{"in": 5, "full": 20}})
				continue
			case text == "session":
				chunk(session)
			case text == "pid":
				chunk(fmt.Sprint(os.Getpid()))
			case text == "fail":
				send(map[string]any{"jsonrpc": "2.0", "id": f.ID, "error": map[string]any{"code": -32002, "message": "The model connection is unavailable."}})
				continue
			case text == "model":
				chunk(models[session] + os.Getenv("FAKE_MODEL"))
			case text == "mode":
				chunk(modes[session])
			case text == "steer":
				// Like agy, a prompt sent during the turn ends the first prompt
				// and the turn goes on under the new one.
				chunk("counting")
				steer := next("", "session/prompt")
				var sp promptParams
				_ = json.Unmarshal(steer.Params, &sp)
				reply(f.ID, map[string]any{"stopReason": "end_turn"})
				chunk(" then " + sp.Prompt[0].Text)
				reply(steer.ID, map[string]any{"stopReason": "end_turn"})
				continue
			case text == "wait":
				chunk("waiting")
				next("", "session/cancel")
				reply(f.ID, map[string]any{"stopReason": "cancelled"})
				continue
			default:
				chunk(full)
			}
			reply(f.ID, map[string]any{"stopReason": "end_turn"})
		}
	}
}

// project is a checkout holding the fake agent, run from its own folder.
func project(t *testing.T) (dir, root string) {
	t.Helper()
	dir, root = t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir, root
}

// provider is a runner for the fake agent, with its state under root.
// fingerprint, when set, is the launch's, so a test can change it.
func provider(t *testing.T, root string, env ...string) *Provider {
	t.Helper()
	return providerWith(t, root, nil, env...)
}

func providerWith(t *testing.T, root string, fingerprint *string, env ...string) *Provider {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{Kind: "fake", Name: "Fake", Home: "fake", Find: func(cwd string) (Launch, error) {
		fp := executable
		if fingerprint != nil {
			fp = *fingerprint
		}
		return Launch{ID: "fake", Name: "Fake", Command: executable, Dir: filepath.Dir(executable), Project: cwd, Fingerprint: fp}, nil
	}}
	p := NewWith(agent.Dependencies{Root: root, Context: t.Context(), Env: append([]string{"REPOGO_FAKE_ACP=1"}, env...),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, cfg)
	t.Cleanup(p.Close)
	return p
}

// turn is what one Send said: its streamed text, events and the new chat's id.
type turn struct {
	result agent.Result
	err    error
	text   string
	events []agent.Event
	chat   string
	asked  []agent.Approval
}

// send runs one turn, answering each question with answer(approval). A
// "wait" prompt is stopped as soon as the agent starts answering.
func send(t *testing.T, p *Provider, req agent.TurnRequest, answer func(agent.Approval) string) turn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var mu sync.Mutex
	var out turn
	var text strings.Builder
	stream := agent.TurnIO{TurnID: "turn-" + req.Prompt,
		Emit: func(e agent.Event) {
			mu.Lock()
			defer mu.Unlock()
			out.events = append(out.events, e)
			if e.Kind == agent.EventText {
				text.WriteString(e.Text)
				if req.Prompt == "wait" {
					cancel()
				}
			}
		},
		Session: func(id, _ string) error { out.chat = id; return nil },
		Ask: func(_ context.Context, a agent.Approval) (json.RawMessage, error) {
			mu.Lock()
			out.asked = append(out.asked, a)
			mu.Unlock()
			raw, _ := json.Marshal(answer(a))
			return raw, nil
		},
	}
	out.result, out.err = p.Send(ctx, req, stream)
	out.text = text.String()
	return out
}

// sendRaw runs a turn that answers its one question with raw JSON.
func sendRaw(t *testing.T, p *Provider, req agent.TurnRequest, reply json.RawMessage) turn {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var out turn
	var text strings.Builder
	var mu sync.Mutex
	stream := agent.TurnIO{TurnID: "turn-raw-" + req.Prompt,
		Emit: func(e agent.Event) {
			mu.Lock()
			defer mu.Unlock()
			if e.Kind == agent.EventText {
				text.WriteString(e.Text)
			}
		},
		Session: func(id, _ string) error { out.chat = id; return nil },
		Ask:     func(context.Context, agent.Approval) (json.RawMessage, error) { return reply, nil },
	}
	out.result, out.err = p.Send(ctx, req, stream)
	out.text = text.String()
	return out
}

func allowAll(a agent.Approval) string {
	return a.Options[0].OptionID
}

// history is the chat as the session store reads it back.
func history(t *testing.T, p *Provider, id string) []agent.Event {
	t.Helper()
	metas, err := p.Sessions().List()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range metas {
		if m.ID == id {
			events, err := session.ReadAll(m, p.Sessions())
			if err != nil {
				t.Fatal(err)
			}
			return events
		}
	}
	t.Fatalf("chat %s not listed in %+v", id, metas)
	return nil
}

func kinds(events []agent.Event) []string {
	var out []string
	for _, e := range events {
		out = append(out, string(e.Kind)+":"+e.Text)
	}
	return out
}

func TestNewChatStreamsAndKeepsItsTranscript(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root)
	first := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "hello"}, allowAll)
	if first.err != nil {
		t.Fatal(first.err)
	}
	if first.chat == "" || first.result.SessionID != first.chat {
		t.Fatalf("chat id %q, result %q", first.chat, first.result.SessionID)
	}
	if first.text != "Hello" || first.result.Usage.ContextUsed != 10 || first.result.Usage.ContextSize != 100 {
		t.Fatalf("text %q usage %+v", first.text, first.result.Usage)
	}
	// Picking the agent is the go-ahead: nothing is asked before it runs.
	if len(first.asked) != 0 {
		t.Fatalf("asked %+v", first.asked)
	}
	got := strings.Join(kinds(history(t, p, first.chat)), " | ")
	if got != "turn_started: | user_message:hello | text:Hello | turn_finished:" {
		t.Fatalf("history %s", got)
	}

	// A second chat on a host started afresh is a chat of its own.
	again := provider(t, root)
	second := send(t, again, agent.TurnRequest{Cwd: dir, Prompt: "hello"}, allowAll)
	if second.err != nil || len(second.asked) != 0 || second.chat == first.chat {
		t.Fatalf("second chat: err %v asked %+v", second.err, second.asked)
	}
}

// With Shows set, a thought with no call the apps show beside it is kept as a
// loose one; unset, every thought is kept as reasoning. Live, all are reasoning.
func TestThoughtsWithNoCallBesideThemAreKeptApart(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root)
	thoughts := func(events []agent.Event) string {
		var out []string
		for _, e := range events {
			switch {
			case e.Kind == agent.EventReasoning || e.Kind == agent.EventText:
				out = append(out, e.Text)
			case e.Kind == agent.EventThought:
				out = append(out, "("+e.Text+")")
			case e.Kind == agent.EventToolCall:
				out = append(out, "["+e.Tool.Name+"]")
			}
		}
		return strings.Join(out, " | ")
	}
	all := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "thoughts"}, allowAll)
	if got := thoughts(history(t, p, all.chat)); all.err != nil || !strings.HasPrefix(got, "before text | Looking.") || !strings.HasSuffix(got, "at the end") {
		t.Fatalf("unset: %s %v", got, all.err)
	}
	p.cfg.Shows = func(call agent.ToolCall) bool { return call.Name != "list" }
	some := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "thoughts"}, allowAll)
	live := "before text | Looking. | before  | a call | [look] | after a call | Found. | before a list | [list] | Done. | at the end"
	if got := thoughts(some.events); some.err != nil || got != live {
		t.Fatalf("live: %s %v", got, some.err)
	}
	want := "(before text) | Looking. | before a call | [look] | after a call | Found. | [list] | (before a list) | Done. | (at the end)"
	if got := thoughts(history(t, p, some.chat)); got != want {
		t.Fatalf("kept: %s", got)
	}
}

// An agent that counts tokens in its result's _meta has them read there, and
// the chat keeps the newest context a turn reported.
func TestTokensInTheResultsMetaReachTheTurnAndTheChat(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root)
	p.cfg.Usage = func(agentMeta, result json.RawMessage) agent.Usage {
		var a struct{ Window int64 }
		var r struct{ In, Full int64 }
		_ = json.Unmarshal(agentMeta, &a)
		_ = json.Unmarshal(result, &r)
		return agent.Usage{InputTokens: r.In, ContextUsed: r.Full, ContextSize: a.Window}
	}
	got := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "tokens"}, allowAll)
	if got.err != nil {
		t.Fatal(got.err)
	}
	if u := got.result.Usage; u.InputTokens != 5 || u.ContextUsed != 20 || u.ContextSize != 200 {
		t.Fatalf("usage %+v", u)
	}
	// A turn that reports none leaves the chat's last reading.
	if next := send(t, p, agent.TurnRequest{Cwd: dir, SessionID: got.chat, Prompt: "session"}, allowAll); next.err != nil {
		t.Fatal(next.err)
	}
	metas, err := p.sessions.List()
	if err != nil || len(metas) != 1 || metas[0].ContextUsed != 20 || metas[0].ContextSize != 200 {
		t.Fatalf("chats %+v %v", metas, err)
	}
}

// A changed launch may run another command, so the agent restarts with it.
func TestChangedLaunchRestartsTheAgent(t *testing.T) {
	dir, root := project(t)
	fingerprint := "first"
	p := providerWith(t, root, &fingerprint)
	before := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "pid"}, allowAll)
	fingerprint = "second"
	after := send(t, p, agent.TurnRequest{Cwd: dir, SessionID: before.chat, Prompt: "pid"}, allowAll)
	if before.err != nil || after.err != nil || before.text == "" || strings.HasSuffix(after.text, before.text) {
		t.Fatalf("before %q (%v), after %q (%v)", before.text, before.err, after.text, after.err)
	}
}

func TestToolCallAsksWithTheAgentsOptions(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root)
	got := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "tool"}, allowAll)
	if got.err != nil {
		t.Fatal(got.err)
	}
	if len(got.asked) != 1 {
		t.Fatalf("asked %+v", got.asked)
	}
	tool := got.asked[0]
	if tool.CallID != "t1" || tool.Title != "Roll dice" || tool.Kind != "execute" || string(tool.Input) != `{"count":2}` ||
		len(tool.Options) != 2 || tool.Options[0].Kind != "allow_once" {
		t.Fatalf("tool approval %+v", tool)
	}
	var call, result *agent.ToolCall
	for _, e := range history(t, p, got.chat) {
		switch e.Kind {
		case agent.EventToolCall:
			call = e.Tool
		case agent.EventToolResult:
			result = e.Tool
		}
	}
	if call == nil || call.Name != "Roll dice" || string(call.Input) != `{"count":2}` {
		t.Fatalf("call %+v", call)
	}
	if result == nil || result.CallID != "t1" || result.Output != "4" || result.IsError {
		t.Fatalf("result %+v", result)
	}
}

func TestStopCancelsTheAgentsTurn(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root)
	got := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "wait"}, allowAll)
	if !errors.Is(got.err, context.Canceled) || got.result.StopReason != stopCancelled {
		t.Fatalf("err %v stop %q", got.err, got.result.StopReason)
	}
	// The process confirmed the cancel, so it is kept for the next message.
	next := send(t, p, agent.TurnRequest{Cwd: dir, SessionID: got.chat, Prompt: "hello"}, allowAll)
	if next.err != nil || next.text != "Hello" {
		t.Fatalf("after stop: %v %q", next.err, next.text)
	}
}

func TestRestartedAgentGetsTheConversationOrReopensIt(t *testing.T) {
	for _, load := range []bool{false, true} {
		dir, root := project(t)
		env := []string{}
		if load {
			env = append(env, "REPOGO_FAKE_ACP_LOAD=1")
		}
		first := send(t, provider(t, root, env...), agent.TurnRequest{Cwd: dir, Prompt: "hello"}, allowAll)
		if first.err != nil {
			t.Fatal(first.err)
		}
		// A new host has no process for the chat and starts one.
		later := send(t, provider(t, root, env...), agent.TurnRequest{Cwd: dir, SessionID: first.chat, Prompt: "echo"}, allowAll)
		if later.err != nil {
			t.Fatal(later.err)
		}
		if load {
			if later.text != "echo" {
				t.Fatalf("reopened session got %q", later.text)
			}
			continue
		}
		if !strings.Contains(later.text, "User: hello") || !strings.Contains(later.text, "You: Hello") ||
			strings.Contains(later.text, "User: echo") || !strings.HasSuffix(later.text, "echo") {
			t.Fatalf("new session got %q", later.text)
		}
	}
}

// A form the agent sends is the phone's question card: choices by their
// titles, read back as the values the agent wrote.
func TestQuestionsAreAskedAndAnsweredWithTheAgentsValues(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root)
	// The first turn only records what was asked; its answer isn't a form's.
	var asked agent.Approval
	got := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "question"}, func(a agent.Approval) string {
		asked = a
		return ""
	})
	if asked.Kind != agent.ApprovalQuestion || asked.CallID != "ask1" || len(asked.Questions) != 1 || asked.Questions[0].Text != "Which fruit?" ||
		len(asked.Questions[0].Options) != 2 || asked.Questions[0].Options[1].Label != "Banana" {
		t.Fatalf("asked %+v", asked)
	}
	// The phone answers a question with an object keyed by its id.
	for prompt, reply := range map[string]string{"question": `{"answer":"Banana"}`, "free text": `{"answer":"Kiwi"}`} {
		res := sendRaw(t, p, agent.TurnRequest{Cwd: dir, SessionID: got.chat, Prompt: prompt}, json.RawMessage(reply))
		want := map[string]string{"question": "accept b", "free text": "accept Kiwi"}[prompt]
		if res.err != nil || res.text != want {
			t.Fatalf("%s: %v %q, want %q", prompt, res.err, res.text, want)
		}
	}
}

// Grok asks with its own request; the phone's answers go back by question
// text, several picks comma separated, and a dismissed card cancels.
func TestGrokQuestionsAreAskedAndAnsweredByQuestion(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root)
	var asked agent.Approval
	got := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "grok question"}, func(a agent.Approval) string {
		asked = a
		return ""
	})
	if asked.Kind != agent.ApprovalQuestion || asked.CallID != "ask2" || len(asked.Questions) != 2 ||
		asked.Questions[0].Text != "Which fruit?" || asked.Questions[0].MultiSelect || !asked.Questions[1].MultiSelect ||
		asked.Questions[0].Options[1].Description != "Yellow" {
		t.Fatalf("asked %+v", asked)
	}
	res := sendRaw(t, p, agent.TurnRequest{Cwd: dir, SessionID: got.chat, Prompt: "grok question"},
		json.RawMessage(`{"0":"Banana","1":["Red","Blue"]}`))
	if want := "accepted Banana / Red, Blue"; res.err != nil || res.text != want {
		t.Fatalf("%v %q, want %q", res.err, res.text, want)
	}
}

// Grok's plan is approved on the card Claude's is, the plan in its input;
// anything but a yes keeps it planning.
func TestGrokPlanIsApprovedOnThePlanCard(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root)
	var asked agent.Approval
	got := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "grok plan"}, func(a agent.Approval) string {
		asked = a
		return "approve"
	})
	if asked.Kind != "switch_mode" || asked.CallID != "plan1" || string(asked.Input) != `{"plan":"- Write hello.txt"}` || len(asked.Options) != 2 {
		t.Fatalf("asked %+v", asked)
	}
	if got.err != nil || got.text != "approved" {
		t.Fatalf("%v %q, want approved", got.err, got.text)
	}
	res := send(t, p, agent.TurnRequest{Cwd: dir, SessionID: got.chat, Prompt: "grok plan"}, func(agent.Approval) string { return "reject" })
	if res.err != nil || res.text != "request_changes" {
		t.Fatalf("%v %q, want request_changes", res.err, res.text)
	}
}

// A failure reads as the agent's own words; the transport's stays in the log.
func TestFailuresReadAsTheAgentsWords(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root)
	got := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "fail"}, allowAll)
	if got.err == nil || got.err.Error() != "Fake couldn't answer: The model connection is unavailable." {
		t.Fatalf("err %v", got.err)
	}
}

// A chat's row names the model its newest turn ran on.
func TestSessionsNameTheModel(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root, "REPOGO_FAKE_ACP_MODELS=1")
	got := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "hello", Config: agent.TurnConfig{Model: "smart"}}, allowAll)
	if got.err != nil {
		t.Fatal(got.err)
	}
	metas, err := p.Sessions().List()
	if err != nil || len(metas) != 1 {
		t.Fatalf("metas %+v %v", metas, err)
	}
	if m := metas[0]; m.Model != "smart" || m.ModelLabel != "Smart" || m.ModelAt.IsZero() {
		t.Fatalf("meta %+v", m)
	}
}

// Every turn names its chat, so the phone follows each turn live.
func TestEveryTurnReportsItsChat(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root)
	first := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "hello"}, allowAll)
	next := send(t, p, agent.TurnRequest{Cwd: dir, SessionID: first.chat, Prompt: "hello"}, allowAll)
	if next.err != nil || next.chat != first.chat {
		t.Fatalf("follow-up turn reported %q, want %q (%v)", next.chat, first.chat, next.err)
	}
}

// One process serves every chat with an agent: eve, for one, refuses a
// second instance in its folder.
func TestChatsWithOneAgentShareItsProcess(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root)
	first := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "pid"}, allowAll)
	second := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "pid"}, allowAll)
	if first.err != nil || second.err != nil {
		t.Fatal(first.err, second.err)
	}
	if first.chat == second.chat || first.text == "" || first.text != second.text {
		t.Fatalf("chats %s %s ran in processes %q and %q", first.chat, second.chat, first.text, second.text)
	}
	// Each keeps its own session: the first chat's next turn is still its own.
	again := send(t, p, agent.TurnRequest{Cwd: dir, SessionID: first.chat, Prompt: "hello"}, allowAll)
	if again.err != nil || again.text != "Hello" {
		t.Fatalf("first chat again: %v %q", again.err, again.text)
	}
}

// An agent that offers models over ACP is set per chat.
func TestACPModelsAreSetPerChatAndListed(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root, "REPOGO_FAKE_ACP_MODELS=1")
	first := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "model"}, allowAll)
	if first.err != nil || first.text != "fast" {
		t.Fatalf("default model: %v %q", first.err, first.text)
	}
	smart := send(t, p, agent.TurnRequest{Cwd: dir, SessionID: first.chat, Prompt: "model", Config: agent.TurnConfig{Model: "smart"}}, allowAll)
	if smart.err != nil || smart.text != "smart" {
		t.Fatalf("picked model: %v %q", smart.err, smart.text)
	}
	// No model is the default the app picked: the chat goes back to it.
	back := send(t, p, agent.TurnRequest{Cwd: dir, SessionID: first.chat, Prompt: "model"}, allowAll)
	if back.err != nil || back.text != "fast" {
		t.Fatalf("back to the default: %v %q", back.err, back.text)
	}
	// Another chat on the same process keeps its own.
	other := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "model"}, allowAll)
	if other.err != nil || other.text != "fast" {
		t.Fatalf("other chat: %v %q", other.err, other.text)
	}
	if bad := send(t, p, agent.TurnRequest{Cwd: dir, SessionID: first.chat, Prompt: "model", Config: agent.TurnConfig{Model: "huge"}}, allowAll); bad.err == nil {
		t.Fatal("a model the agent doesn't offer was accepted")
	}
}

func TestRenameKeepsTheNewestTitle(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root)
	got := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "hello"}, allowAll)
	metas, _ := p.Sessions().List()
	for _, title := range []string{"First", "Second"} {
		if err := p.sessions.Rename(metas[0], title); err != nil {
			t.Fatal(err)
		}
	}
	metas, _ = p.Sessions().List()
	if len(metas) != 1 || metas[0].ID != got.chat || metas[0].Title != "Second" || metas[0].Cwd != dir {
		t.Fatalf("metas %+v", metas)
	}
}

func TestSwitchACPReservesTranscriptBeforePrompt(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root, "REPOGO_FAKE_ACP_MODELS=1")
	m := agent.NewManager(p.deps.Log, agent.Hooks{
		Session:   func(agent.TurnStatus) {},
		Status:    func(agent.TurnStatus, agent.ChatStatus, time.Time) {},
		SaveQueue: func(string, []agent.StoredTurn) error { return nil },
	}, p)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req := agent.TurnRequest{Agent: p.Kind(), ChatID: "claude:first", Cwd: dir, Prompt: "hello"}
	rejected := errors.New("cannot reserve")
	if _, err := m.SendSwitch(ctx, req, func(string, string) error { return rejected }); !errors.Is(err, rejected) {
		t.Fatal(err)
	}
	if metas, err := p.Sessions().List(); err != nil || len(metas) != 0 {
		t.Fatal("orphan transcript", metas, err)
	}

	for i := 0; i < 2; i++ {
		var reserved string
		status, err := m.SendSwitch(ctx, req, func(id, turn string) error {
			if id == "" || reserved != "" || req.SessionID != "" && req.SessionID != id {
				return errors.New("unexpected session")
			}
			file, err := os.ReadFile(p.sessions.path(id))
			if err != nil {
				return err
			}
			if strings.Count(string(file), string(agent.EventUserMessage)) != i {
				return errors.New("prompt written before reservation")
			}
			reserved = id
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		done, reply, err := m.Wait(ctx, status.TurnID)
		if err != nil || done.State != agent.StateDone || done.ChatID != req.ChatID || done.SessionID != reserved || reply != "Hello" {
			t.Fatal(done, reply, err)
		}
		testwait.For(t, "settled ACP turn", func() bool { return m.ActiveChats() == 0 })
		req.SessionID = reserved
	}
	if metas, err := p.Sessions().List(); err != nil || len(metas) != 1 || len(history(t, p, req.SessionID)) != 8 {
		t.Fatal(metas, err)
	}
}
