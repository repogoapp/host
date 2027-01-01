package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/codexappserver"
)

func TestMain(m *testing.M) {
	if os.Getenv("REPOGO_FAKE_CODEX") == "1" {
		// `codex queue` leaves what it queued in Codex's home.
		if len(os.Args) > 1 && os.Args[1] == "queue" {
			_ = os.WriteFile(filepath.Join(os.Getenv("CODEX_HOME"), "queued"), []byte(strings.Join(os.Args[1:], " ")), 0o600)
			os.Exit(0)
		}
		fakeAppServer()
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

// fakeAppServer answers like `codex app-server`, choosing what a turn does
// from its prompt's text.
func fakeAppServer() {
	out := json.NewEncoder(os.Stdout)
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 64<<10), 1<<20)
	send := func(v any) { _ = out.Encode(v) }
	notify := func(method string, params map[string]any) { send(map[string]any{"method": method, "params": params}) }
	thread, turns := "", 0
	var wrote time.Time
	injected := false
	// The turn left running for steers, and whether it is planning.
	active, planning := "", false
	// ask sends Codex's own request and reads until the host answers it.
	ask := func(method string, params map[string]any) json.RawMessage {
		send(map[string]any{"id": 900, "method": method, "params": params})
		for in.Scan() {
			var f frame
			if json.Unmarshal(in.Bytes(), &f) == nil && string(f.ID) == "900" && f.Method == "" {
				return f.Result
			}
		}
		os.Exit(13)
		return nil
	}
	for in.Scan() {
		var f frame
		if json.Unmarshal(in.Bytes(), &f) != nil {
			os.Exit(12)
		}
		var p struct {
			ThreadID            string         `json:"threadId"`
			TurnID              string         `json:"turnId"`
			ExpectedTurnID      string         `json:"expectedTurnId"`
			LastTurnID          string         `json:"lastTurnId"`
			ClientUserMessageID string         `json:"clientUserMessageId"`
			Model               string         `json:"model"`
			Effort              string         `json:"effort"`
			Config              map[string]any `json:"config"`
			CollaborationMode   *struct {
				Mode string `json:"mode"`
			} `json:"collaborationMode"`
			Input []struct {
				Text string `json:"text"`
			} `json:"input"`
		}
		_ = json.Unmarshal(f.Params, &p)
		reply := func(result any) { send(map[string]any{"id": f.ID, "result": result}) }
		switch f.Method {
		case "initialize":
			reply(map[string]any{})
		case "model/list":
			reply(map[string]any{"data": []any{map[string]any{"model": "gpt-5", "isDefault": true}, map[string]any{"model": "gpt-6"}}})
		case "config/read":
			reply(map[string]any{"config": map[string]any{}})
		case "thread/start":
			thread = "thread-new"
			reply(map[string]any{"thread": map[string]any{"id": thread}, "model": "gpt-5", "reasoningEffort": "medium"})
		case "thread/resume":
			if p.ThreadID == "missing" {
				send(map[string]any{"id": f.ID, "error": map[string]any{"code": -32600, "message": "no rollout found"}})
				continue
			}
			if p.ThreadID == "locked" {
				send(map[string]any{"id": f.ID, "error": map[string]any{"code": -32600, "message": "thread locked already has an active writer"}})
				continue
			}
			if p.Model != "" || p.Config["model_reasoning_effort"] != nil {
				send(map[string]any{"id": f.ID, "error": map[string]any{"code": -32600, "message": "the resume wrote new settings to the thread"}})
				continue
			}
			thread = p.ThreadID
			reply(map[string]any{"thread": map[string]any{"id": thread}, "model": "gpt-5"})
		case "thread/fork":
			if p.ThreadID == "missing" {
				send(map[string]any{"id": f.ID, "error": map[string]any{"code": -32600, "message": "no rollout found"}})
				continue
			}
			thread = "fork-of-" + p.ThreadID
			if p.LastTurnID != "" {
				thread += "-after-" + p.LastTurnID
			}
			reply(map[string]any{"thread": map[string]any{"id": thread}, "model": "gpt-5"})
		case "turn/steer":
			if active == "" || planning {
				send(map[string]any{"id": f.ID, "error": map[string]any{"code": -32600, "message": "no active turn to steer"}})
				continue
			}
			if time.Since(wrote) < replyGrace/2 {
				os.Exit(21) // cut off a message, or raced the turn's end
			}
			if p.ExpectedTurnID != active || p.ClientUserMessageID == "" {
				send(map[string]any{"id": f.ID, "error": map[string]any{"code": -32600, "message": "expected active turn id"}})
				continue
			}
			reply(map[string]any{"turnId": active})
			notify("item/agentMessage/delta", map[string]any{"threadId": thread, "turnId": active, "itemId": "m1", "delta": "+" + p.Input[0].Text})
			notify("turn/completed", map[string]any{"threadId": thread, "turn": map[string]any{"id": active, "status": "completed"}})
			active = ""
		case "turn/interrupt":
			active = ""
			reply(map[string]any{})
			notify("turn/completed", map[string]any{"threadId": thread, "turn": map[string]any{"id": p.TurnID, "status": "interrupted"}})
		case "thread/inject_items":
			var params struct{ Items []json.RawMessage }
			if json.Unmarshal(f.Params, &params) != nil || len(params.Items) != 1 || p.ThreadID != thread {
				os.Exit(20)
			}
			var item struct {
				Type, Role string
				Content    []codexappserver.Input
			}
			if json.Unmarshal(params.Items[0], &item) != nil || item.Type != "message" || item.Role != "user" || len(item.Content) != 1 || item.Content[0].Type != "input_text" {
				os.Exit(21)
			}
			if strings.Contains(item.Content[0].Text, "reject-note") {
				send(map[string]any{"id": f.ID, "error": map[string]any{"code": -32601, "message": "reject-note"}})
				continue
			}
			if !isSyntheticCodexPrompt(item.Content[0].Text) || !strings.Contains(item.Content[0].Text, "private-note") || injected {
				os.Exit(22)
			}
			injected = true
			reply(map[string]any{})
		case "turn/start":
			turns++
			turn := "turn-" + string(rune('0'+turns))
			text := ""
			for _, i := range p.Input {
				text += i.Text
			}
			delta := func(thread, s string) {
				notify("item/agentMessage/delta", map[string]any{"threadId": thread, "turnId": turn, "itemId": "m1", "delta": s})
			}
			done := func() {
				notify("turn/completed", map[string]any{"threadId": thread, "turn": map[string]any{"id": turn, "status": "completed"}})
			}
			if text == "fast" {
				delta(thread, "fast")
				done()
				reply(map[string]any{"turn": map[string]any{"id": turn, "status": "inProgress"}})
				continue
			}
			reply(map[string]any{"turn": map[string]any{"id": turn, "status": "inProgress"}})
			// The page a message under way stays open for, until it answers.
			text, writing, _ := strings.Cut(text, " until ")
			switch text {
			case "handoff-check":
				if injected {
					delta(thread, "received")
					injected = false
				} else {
					delta(thread, "ordinary")
				}
			case "model":
				delta(thread, "["+p.Model+"]")
			case "settings":
				delta(thread, p.Model+" "+p.Effort)
			case "die":
				os.Exit(17)
			case "stop":
				delta(thread, "started")
				continue
			case "write", "write last":
				// A message under way: a steer sent now would cut it off.
				active = turn
				notify("item/started", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{"id": "m1", "type": "agentMessage"}})
				delta(thread, "started")
				if answer, err := http.Get(writing); err == nil {
					answer.Body.Close()
				}
				wrote = time.Now()
				notify("item/completed", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{"id": "m1", "type": "agentMessage", "text": "started"}})
				if text == "write" {
					continue
				}
			case "wait":
				active, planning = turn, p.CollaborationMode != nil && p.CollaborationMode.Mode == "plan"
				delta(thread, "started")
				continue
			case "hello":
				delta(thread, "hel")
				delta(thread, "lo")
				notify("thread/tokenUsage/updated", map[string]any{"threadId": thread, "turnId": turn, "tokenUsage": map[string]any{
					"last":  map[string]int{"inputTokens": 20, "cachedInputTokens": 5, "outputTokens": 3, "totalTokens": 23},
					"total": map[string]int{"inputTokens": 20, "cachedInputTokens": 5, "outputTokens": 3, "totalTokens": 23}, "modelContextWindow": 1000}})
			case "markers":
				// A marker split across deltas; the turn ends before the last
				// message completes, as the fake's other turns do.
				for _, d := range []string{"Done. :codex-follow", `up[Run tests]{prompt="Run`, ` them"}`, "\n::browser-", `complete{title="Checked"}`} {
					delta(thread, d)
				}
				notify("item/completed", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{"id": "m1", "type": "agentMessage", "text": "unused"}})
				notify("item/completed", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{"id": "m2", "type": "agentMessage", "text": `::inbox-item{title="t" summary="s"}`}})
				notify("item/agentMessage/delta", map[string]any{"threadId": thread, "turnId": turn, "itemId": "m3", "delta": "\nEnd:"})
			case "subagent":
				delta("child-thread", "theirs")
				delta(thread, "mine")
			case "tool":
				notify("item/started", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{"id": "call_1", "type": "commandExecution", "command": "ls", "cwd": "/w", "status": "inProgress"}})
				notify("item/completed", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{"id": "call_1", "type": "commandExecution", "command": "ls", "cwd": "/w", "status": "completed", "aggregatedOutput": "ok", "exitCode": 0}})
				notify("item/completed", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{"id": "m2", "type": "agentMessage", "text": "whole"}})
				notify("item/completed", map[string]any{"threadId": thread, "turnId": turn, "item": map[string]any{"id": "call_4", "type": "agentMessage", "text": "Which?\n- Yes\n- No", "delivery": "async"}})
			case "approve":
				answer := ask("item/commandExecution/requestApproval", map[string]any{"threadId": thread, "turnId": turn, "itemId": "call_2", "command": "rm -rf build", "cwd": "/w",
					"availableDecisions":          []any{"accept", map[string]any{"acceptWithExecpolicyAmendment": map[string]any{"execpolicy_amendment": []string{"rm"}}}, "acceptForSession", "decline", "cancel"},
					"proposedExecpolicyAmendment": []string{"rm"}})
				delta(thread, string(answer))
			case "ask":
				answer := ask("item/tool/requestUserInput", map[string]any{"threadId": thread, "turnId": turn, "itemId": "call_3", "isBlocking": true,
					"questions": []any{map[string]any{"id": "color", "header": "Color", "question": "Which color?", "isOther": true,
						"options": []any{map[string]string{"label": "Blue", "description": ""}}}}})
				delta(thread, string(answer))
			case "own":
				answer := ask("mcpServer/elicitation/request", map[string]any{"threadId": thread, "serverName": agent.ToolsServer, "mode": "form", "message": "Run browser?", "requestedSchema": map[string]any{"type": "object", "properties": map[string]any{}}})
				delta(thread, string(answer))
			}
			done()
		}
	}
}

func testRunner(t *testing.T) *runner {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	r := &runner{deps: agent.Dependencies{Root: root, Context: t.Context(), Env: []string{"REPOGO_FAKE_CODEX=1"},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, executable: func() string { return executable }, home: root}
	t.Cleanup(r.Close)
	return r
}

// turnOf runs one turn and returns what it said and the events it emitted.
func turnOf(t *testing.T, r *runner, req agent.TurnRequest, ask func(agent.Approval) json.RawMessage) (agent.Result, string, []agent.Event, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var text strings.Builder
	var events []agent.Event
	io := agent.TurnIO{TurnID: "turn", Emit: func(e agent.Event) {
		events = append(events, e)
		if e.Kind == agent.EventText {
			text.WriteString(e.Text)
		}
	}, Ask: func(_ context.Context, a agent.Approval) (json.RawMessage, error) {
		// Every test folder is new to Codex: these turns answer its trust
		// card Not now, which changes nothing Codex runs (trust_test.go).
		if strings.HasPrefix(a.CallID, "trust:") {
			return json.Marshal(agent.TrustNo)
		}
		return ask(a), nil
	}}
	result, err := r.Send(ctx, req, io)
	return result, text.String(), events, err
}

func TestRunnerStreamsReusesAndResumes(t *testing.T) {
	r := testRunner(t)
	req := agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: "hello"}
	first, text, _, err := turnOf(t, r, req, nil)
	if err != nil {
		t.Fatal(err)
	}
	if text != "hello" || first.SessionID != "thread-new" {
		t.Fatalf("first turn %#v said %q", first, text)
	}
	if u := first.Usage; u.InputTokens != 15 || u.CacheReadTokens != 5 || u.OutputTokens != 3 || u.ContextSize != 1000 {
		t.Fatalf("usage %#v", u)
	}
	req.ChatID, req.SessionID = agent.ChatID(agent.KindCodex, first.SessionID), first.SessionID
	session, _ := r.pool.Get(req.ChatID)
	r.pool.Release(req.ChatID, session)
	if _, _, _, err := turnOf(t, r, req, nil); err != nil {
		t.Fatal(err)
	}
	reused, _ := r.pool.Get(req.ChatID)
	r.pool.Release(req.ChatID, reused)
	if reused != session {
		t.Fatal("did not reuse the app server")
	}
	r.Close()
	resumed, _, _, err := turnOf(t, r, req, nil)
	if err != nil || resumed.SessionID != first.SessionID {
		t.Fatalf("resume %#v: %v", resumed, err)
	}
}

// Codex's app-only markers never reach the chat, even split across deltas,
// and a follow-up keeps its label.
func TestLiveTextDropsCodexMarkers(t *testing.T) {
	r := testRunner(t)
	_, text, _, err := turnOf(t, r, agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: "markers"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := "Done. Run tests\n\nEnd:"; text != want {
		t.Fatalf("said %q, want %q", text, want)
	}
}

// Picking the default sends no model; a thread set off it goes back, once.
func TestUnsetModelMovesThreadBackToDefault(t *testing.T) {
	r := testRunner(t)
	req := agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: "model"}
	var said []string
	for _, model := range []string{"gpt-6", "", ""} {
		req.Config.Model = model
		result, text, _, err := turnOf(t, r, req, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.ChatID, req.SessionID = agent.ChatID(agent.KindCodex, result.SessionID), result.SessionID
		said = append(said, text)
	}
	if want := []string{"[gpt-6]", "[gpt-5]", "[]"}; !slices.Equal(said, want) {
		t.Fatalf("turns ran %q, want %q", said, want)
	}
}

// Codex writes settings that differ into the thread's file as it resumes, and
// a switch back to it then takes the file for changed elsewhere.
func TestResumeLeavesNewSettingsToTheTurn(t *testing.T) {
	r := testRunner(t)
	_, text, _, err := turnOf(t, r, agent.TurnRequest{ChatID: "codex:old", SessionID: "old", Cwd: t.TempDir(), Prompt: "settings",
		Config: agent.TurnConfig{Model: "gpt-6", ReasoningLevel: "high"}}, nil)
	if err != nil || text != "gpt-6 high" {
		t.Fatalf("turn ran on %q: %v", text, err)
	}
}

func TestResumeFailureIsAnErrorNotAFork(t *testing.T) {
	r := testRunner(t)
	_, _, _, err := turnOf(t, r, agent.TurnRequest{ChatID: "codex:missing", SessionID: "missing", Cwd: t.TempDir(), Prompt: "hello"}, nil)
	if err == nil || !strings.Contains(err.Error(), "reopen Codex chat") {
		t.Fatalf("got %v", err)
	}
}

// A chat another Codex app holds gets the prompt through Codex's queue,
// which that app reads.
func TestResumeRefusedByAnotherWriterQueues(t *testing.T) {
	r := testRunner(t)
	result, _, _, err := turnOf(t, r, agent.TurnRequest{ChatID: "codex:locked", SessionID: "locked", Cwd: t.TempDir(), Prompt: "hello there"}, nil)
	if err != nil || result.StopReason != "queued" || result.SessionID != "locked" {
		t.Fatalf("got %#v, %v", result, err)
	}
	queued, err := os.ReadFile(filepath.Join(r.home, "queued"))
	if err != nil || string(queued) != "queue --thread locked --message hello there" {
		t.Fatalf("queued %q: %v", queued, err)
	}
}

// The queue takes text only, so a turn with files still says where the chat is.
func TestResumeRefusedWithAttachmentsSaysWhere(t *testing.T) {
	r := testRunner(t)
	_, _, _, err := turnOf(t, r, agent.TurnRequest{ChatID: "codex:locked", SessionID: "locked", Cwd: t.TempDir(), Prompt: "look",
		Attachments: []agent.Attachment{{Name: "a.png", Path: "/tmp/a.png"}}}, nil)
	if !errors.Is(err, errOpenElsewhere) {
		t.Fatalf("got %v", err)
	}
}

func TestTurnThatCompletesBeforeStartAnswersSettles(t *testing.T) {
	_, text, _, err := turnOf(t, testRunner(t), agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: "fast"}, nil)
	if err != nil || text != "fast" {
		t.Fatalf("said %q: %v", text, err)
	}
}

func TestSubagentThreadDoesNotSpeakInTheChat(t *testing.T) {
	_, text, _, err := turnOf(t, testRunner(t), agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: "subagent"}, nil)
	if err != nil || text != "mine" {
		t.Fatalf("said %q: %v", text, err)
	}
}

func TestToolCallsCarryTheirRolloutNames(t *testing.T) {
	_, text, events, err := turnOf(t, testRunner(t), agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: "tool"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var call, result *agent.ToolCall
	var messages []string
	for _, e := range events {
		switch e.Kind {
		case agent.EventToolCall:
			call = e.Tool
		case agent.EventToolResult:
			result = e.Tool
		case agent.EventMessage:
			messages = append(messages, e.Text)
		}
	}
	if call == nil || call.Name != "exec_command" || call.CallID != "call_1" || !strings.Contains(string(call.Input), `"cmd":"ls"`) {
		t.Fatalf("call %#v", call)
	}
	if result == nil || result.Output != "ok" || result.IsError {
		t.Fatalf("result %#v", result)
	}
	if text != "whole" {
		t.Fatalf("a message that arrived whole said %q; an async one is no prose", text)
	}
	if !slices.Equal(messages, []string{"Which?\n- Yes\n- No"}) {
		t.Fatalf("messages %q, want the async one", messages)
	}
}

func TestApprovalOffersCodexDecisionsInOrder(t *testing.T) {
	var asked agent.Approval
	_, text, _, err := turnOf(t, testRunner(t), agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: "approve"}, func(a agent.Approval) json.RawMessage {
		asked = a
		return json.RawMessage(`"acceptWithExecpolicyAmendment"`)
	})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, o := range asked.Options {
		ids = append(ids, o.OptionID)
	}
	want := []string{"accept", "acceptWithExecpolicyAmendment", "acceptForSession", "decline", "cancel"}
	if !slices.Equal(ids, want) || asked.CallID != "call_2" || asked.Kind != "execute" || asked.Title != "rm -rf build" {
		t.Fatalf("asked %#v", asked)
	}
	if text != `{"decision":{"acceptWithExecpolicyAmendment":{"execpolicy_amendment":["rm"]}}}` {
		t.Fatalf("Codex got %s", text)
	}
}

func TestQuestionAnswersGoBackByID(t *testing.T) {
	var asked agent.Approval
	_, text, _, err := turnOf(t, testRunner(t), agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: "ask"}, func(a agent.Approval) json.RawMessage {
		asked = a
		return json.RawMessage(`{"color":"Blue","color_other":" teal "}`)
	})
	if err != nil {
		t.Fatal(err)
	}
	if asked.Kind != agent.ApprovalQuestion || len(asked.Questions) != 1 || asked.Questions[0].CustomID != "color_other" {
		t.Fatalf("asked %#v", asked)
	}
	if text != `{"answers":{"color":{"answers":["Blue","teal"]}}}` {
		t.Fatalf("Codex got %s", text)
	}
}

func TestOwnToolsRunWithoutAsking(t *testing.T) {
	_, text, _, err := turnOf(t, testRunner(t), agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: "own"}, func(agent.Approval) json.RawMessage {
		t.Error("asked about RepoGo's own tool")
		return nil
	})
	if err != nil || text != `{"action":"accept","content":{}}` {
		t.Fatalf("Codex got %s: %v", text, err)
	}
}

func TestStopAndProcessDeath(t *testing.T) {
	for _, prompt := range []string{"stop", "die"} {
		t.Run(prompt, func(t *testing.T) {
			r := testRunner(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			io := agent.TurnIO{TurnID: "turn", Emit: func(e agent.Event) {
				if e.Text == "started" {
					cancel()
				}
			}}
			result, err := r.Send(ctx, agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: prompt}, io)
			if err == nil {
				t.Fatal("expected a stopped or dead turn to fail")
			}
			if prompt == "stop" && result.StopReason != "cancelled" {
				t.Fatalf("stopped turn %#v", result)
			}
			if prompt == "die" && !strings.Contains(err.Error(), "17") {
				t.Fatal(err)
			}
		})
	}
}

// A steer lands only in the turn the host is running, and not while it plans.
func TestSteerJoinsTheRunningTurn(t *testing.T) {
	for _, mode := range []string{"default", "plan"} {
		t.Run(mode, func(t *testing.T) {
			r := testRunner(t)
			answer := agent.TurnRequest{ChatID: "codex:thread-new", Prompt: "blue"}
			if err := r.Steer(t.Context(), "turn", "m1", answer); err == nil {
				t.Fatal("steered a chat with no session")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			started := make(chan struct{})
			var text strings.Builder
			io := agent.TurnIO{TurnID: "turn", Emit: func(e agent.Event) {
				text.WriteString(e.Text)
				if e.Text == "started" {
					close(started)
				}
			}}
			done := make(chan error, 1)
			go func() {
				_, err := r.Send(ctx, agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: "wait", Config: agent.TurnConfig{Mode: mode}}, io)
				done <- err
			}()
			<-started
			if err := r.Steer(ctx, "another", "m1", answer); err == nil {
				t.Fatal("steered a turn the host is not running")
			}
			err := r.Steer(ctx, "turn", "m1", answer)
			if mode == "plan" {
				if err == nil {
					t.Fatal("steered a planning turn")
				}
				cancel()
				<-done
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil || text.String() != "started+blue" {
				t.Fatalf("turn said %q: %v", text.String(), err)
			}
		})
	}
}

// A message sent while Codex writes its reply waits for the reply to end, so
// none is cut off. It goes into the turn if the turn goes on; one that ends
// there leaves it unread, and until Codex has it, it can be taken back.
func TestSteerWaitsForTheReplyBeingWritten(t *testing.T) {
	for _, tc := range []struct {
		prompt, want string
		takeBack     bool
	}{
		{prompt: "write", want: "started+blue"},
		{prompt: "write last", want: "started"},
		{prompt: "write last", want: "started", takeBack: true},
	} {
		t.Run(fmt.Sprintf("%s back=%v", tc.prompt, tc.takeBack), func(t *testing.T) {
			t.Parallel()
			r := testRunner(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			started, held := make(chan struct{}), make(chan struct{})
			reply := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				select {
				case <-held:
				case <-t.Context().Done():
				}
			}))
			t.Cleanup(reply.Close)
			read := make(chan string, 1)
			var text strings.Builder
			io := agent.TurnIO{TurnID: "turn", Read: func(id string) { read <- id }, Emit: func(e agent.Event) {
				text.WriteString(e.Text)
				if e.Text == "started" {
					close(started)
				}
			}}
			done := make(chan error, 1)
			go func() {
				_, err := r.Send(ctx, agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: tc.prompt + " until " + reply.URL}, io)
				done <- err
			}()
			<-started
			chat := "codex:thread-new"
			if err := r.Steer(ctx, "turn", "m1", agent.TurnRequest{ChatID: chat, Prompt: "blue"}); err != nil {
				t.Fatal(err)
			}
			if len(read) != 0 {
				t.Fatal("read while the reply was being written")
			}
			if tc.takeBack && (!r.Unsteer(ctx, chat, "m1") || r.Unsteer(ctx, chat, "m1")) {
				t.Fatal("a held message comes back once")
			}
			close(held)
			if err := <-done; err != nil || text.String() != tc.want {
				t.Fatalf("turn said %q: %v", text.String(), err)
			}
			if got := len(read) == 1; got != (tc.prompt == "write") {
				t.Fatalf("read = %v", got)
			}
		})
	}
}

func TestTurnParamsCarryTheTurnsSettings(t *testing.T) {
	s := &liveSession{id: "t", model: "gpt-5", effort: "medium"}
	plan := s.turnParams(agent.TurnRequest{Prompt: "x", Config: agent.TurnConfig{
		Mode: "plan", PermissionMode: agent.PermissionAutoAcceptEdits, ReasoningLevel: "high", FastMode: true}})
	if plan.CollaborationMode == nil || plan.CollaborationMode.Mode != "plan" || plan.CollaborationMode.Settings.Model != "gpt-5" ||
		*plan.CollaborationMode.Settings.ReasoningEffort != "high" {
		t.Fatalf("plan mode %#v", plan.CollaborationMode)
	}
	if plan.ApprovalPolicy != "on-request" || plan.SandboxPolicy.Type != "workspaceWrite" || plan.ServiceTierForTurn != "fast" || plan.Effort != "high" {
		t.Fatalf("plan turn %#v", plan)
	}
	next := s.turnParams(agent.TurnRequest{Prompt: "x", Config: agent.TurnConfig{Model: "gpt-5-mini", PermissionMode: agent.PermissionFullAccess}})
	if next.CollaborationMode.Mode != "default" || next.CollaborationMode.Settings.Model != "gpt-5-mini" {
		t.Fatalf("a turn after a plan keeps planning: %#v", next.CollaborationMode)
	}
	if next.ApprovalPolicy != "never" || next.SandboxPolicy.Type != "dangerFullAccess" || next.ServiceTierForTurn != "default" {
		t.Fatalf("full-access turn %#v", next)
	}
	if kept := s.turnParams(agent.TurnRequest{Prompt: "x"}); kept.ApprovalPolicy != "" || kept.SandboxPolicy != nil || kept.ApprovalsReviewer != "" {
		t.Fatalf("an unset permission changed the thread's: %#v", kept)
	}
}

// Without a reviewer Codex picks its own, a model that says yes for the user.
func TestAPersonReviewsWhatCodexAsks(t *testing.T) {
	s := &liveSession{id: "t", model: "gpt-5"}
	for _, mode := range []agent.PermissionMode{agent.PermissionApprovalRequired, agent.PermissionAutoAcceptEdits, agent.PermissionFullAccess} {
		sent, err := json.Marshal(s.turnParams(agent.TurnRequest{Prompt: "x", Config: agent.TurnConfig{PermissionMode: mode}}))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(sent), `"approvalsReviewer":"user"`) {
			t.Errorf("%s: turn/start leaves the reviewer to Codex: %s", mode, sent)
		}
	}
}

func TestPromptSendsImagesAndMentionsFiles(t *testing.T) {
	input := prompt(agent.TurnRequest{Prompt: "look", Attachments: []agent.Attachment{
		{Name: "shot.png", MimeType: "image/png", Path: "/tmp/shot.png"},
		{Name: "notes.txt", MimeType: "text/plain", Path: "/tmp/notes.txt"},
	}})
	want := []codexappserver.Input{
		{Type: "text", Text: "look"},
		{Type: "localImage", Path: "/tmp/shot.png"},
		{Type: "mention", Name: "notes.txt", Path: "/tmp/notes.txt"},
	}
	if !slices.Equal(input, want) {
		t.Fatalf("input %#v", input)
	}
}

func TestMCPServersBecomeCodexConfig(t *testing.T) {
	config := mcpConfig([]agent.MCPServer{{Type: "http", Name: "linear", URL: "https://mcp.linear.app",
		Headers: []agent.Header{{Name: "Authorization", Value: "Bearer x"}}}})
	got, _ := json.Marshal(config)
	if string(got) != `{"mcp_servers":{"linear":{"http_headers":{"Authorization":"Bearer x"},"url":"https://mcp.linear.app"}}}` {
		t.Fatalf("config %s", got)
	}
	if mcpConfig(nil) != nil {
		t.Fatal("no servers still wrote a table")
	}
}

func TestThreadOpensOnTheTurnsModelAndEffort(t *testing.T) {
	req := agent.TurnRequest{Cwd: "/w", Config: agent.TurnConfig{Model: "gpt-5.5", ReasoningLevel: "high"}}
	got, _ := json.Marshal(threadParams(req, nil, ""))
	if string(got) != `{"cwd":"/w","model":"gpt-5.5","config":{"model_reasoning_effort":"high"}}` {
		t.Fatalf("params %s", got)
	}
	got, _ = json.Marshal(threadParams(agent.TurnRequest{Cwd: "/w"}, nil, ""))
	if string(got) != `{"cwd":"/w"}` {
		t.Fatalf("defaults still overrode Codex's own: %s", got)
	}
}

func TestRunningNamesTheTurnAndItsDevice(t *testing.T) {
	s := &liveSession{key: "codex:t", cwd: "/w"}
	if _, ok := s.Running(); ok {
		t.Fatal("running with no turn bound")
	}
	s.io, s.turnCtx = &agent.TurnIO{TurnID: "turn-1", Device: "phone"}, t.Context()
	running, ok := s.Running()
	if !ok || running.TurnID != "turn-1" || running.ChatID != "codex:t" || running.Device != "phone" || running.Cwd != "/w" {
		t.Fatalf("running %#v", running)
	}
}

func TestSessionRejectedBeforePrompt(t *testing.T) {
	r := testRunner(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req := agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: "hello"}
	rejected := errors.New("session rejected")
	io := agent.TurnIO{TurnID: "turn", RequireLocal: true, Session: func(id, _ string) error {
		if id != "thread-new" {
			t.Fatal(id)
		}
		return rejected
	}}
	if _, err := r.Send(ctx, req, io); !errors.Is(err, rejected) {
		t.Fatal(err)
	}
	if _, ok := r.pool.Get(agent.ChatID(r.Kind(), "thread-new")); ok {
		t.Fatal("aborted thread still pooled")
	}
	req.SessionID = "locked"
	req.ChatID = agent.ChatID(r.Kind(), req.SessionID)
	if _, err := r.Send(ctx, req, io); !errors.Is(err, errOpenElsewhere) {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(r.home, "queued")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("switch queued a prompt to another writer")
	}
}
