package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/claudecode"
	"github.com/repogoapp/host/internal/testwait"
)

func TestMain(m *testing.M) {
	if os.Getenv("REPOGO_FAKE_CLAUDE_RUNNER") == "1" {
		fakeRunner()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fakeRunner() {
	if file := os.Getenv("REPOGO_FAKE_CLAUDE_ARGS"); file != "" {
		if f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			_, _ = f.WriteString(strings.Join(os.Args[1:], " ") + "\n")
			f.Close()
		}
	}
	encoder := json.NewEncoder(os.Stdout)
	scanner := bufio.NewScanner(os.Stdin)
	session := ""
	for i, arg := range os.Args {
		if (arg == "--session-id" || arg == "--resume") && i+1 < len(os.Args) {
			session = os.Args[i+1]
		}
	}
	var pending, held string
	hasHook := false
	say := func(id, text string) {
		_ = encoder.Encode(map[string]any{"type": "assistant", "session_id": session, "message": map[string]any{"id": id, "content": []map[string]string{{"type": "text", "text": text}}}})
	}
	state := func(state string) {
		_ = encoder.Encode(map[string]any{"type": "system", "subtype": "session_state_changed", "state": state})
	}
	result := func(id string, all ...string) {
		_ = encoder.Encode(map[string]any{"type": "result", "subtype": "success", "session_id": session, "user_message_uuid": id, "user_message_uuids": append(all, id)})
	}
	// busy is what Claude is on, and unread the message sent meanwhile, whose
	// frame is echoed only once Claude takes it up.
	var busy, unread string
	var begun bool
	var unreadFrame json.RawMessage
	for scanner.Scan() {
		var frame struct {
			Type      string `json:"type"`
			RequestID string `json:"request_id"`
			UUID      string `json:"uuid"`
			Request   struct {
				Subtype string `json:"subtype"`
				Model   string `json:"model"`
				Message string `json:"message_uuid"`
			} `json:"request"`
			Message claudecode.Assistant `json:"message"`
		}
		if json.Unmarshal(scanner.Bytes(), &frame) != nil {
			os.Exit(12)
		}
		switch frame.Type {
		case "control_request":
			if frame.Request.Subtype == "initialize" {
				hasHook = strings.Contains(scanner.Text(), "UserPromptSubmit") && strings.Contains(scanner.Text(), "prompt-context")
			}
			if file := os.Getenv("REPOGO_FAKE_CLAUDE_MODELS"); file != "" && frame.Request.Subtype == "set_model" {
				if f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
					_, _ = f.WriteString(frame.Request.Model + "\n")
					f.Close()
				}
			}
			answer := map[string]any{}
			if frame.Request.Subtype == "cancel_async_message" {
				answer["cancelled"] = unread != "" && frame.Request.Message == unread && !begun
				if answer["cancelled"] == true {
					unread = ""
				}
			}
			_ = encoder.Encode(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": frame.RequestID, "response": answer}})
			if frame.Request.Subtype == "interrupt" && busy != "" {
				result(busy)
				busy = ""
				if unread != "" { // an interrupt leaves it to run next
					_ = encoder.Encode(unreadFrame)
					say(unread, " ran anyway")
					result(unread)
				}
				state("idle")
				continue
			}
			if frame.Request.Subtype == "interrupt" && pending != "" {
				_ = encoder.Encode(map[string]any{"type": "result", "subtype": "success", "session_id": session, "user_message_uuid": pending})
			}
		case "user":
			prompt := ""
			for _, block := range frame.Message.Content {
				prompt += block.Text
			}
			if busy != "" {
				switch {
				case prompt == "finish":
					answered := []string{frame.UUID}
					if begun { // echoed only now, a moment after it began
						_ = encoder.Encode(unreadFrame)
						answered = append(answered, unread)
					}
					_ = encoder.Encode(json.RawMessage(scanner.Bytes()))
					result(busy, answered...)
					state("idle")
					busy = ""
				case unread == "":
					unread, unreadFrame = frame.UUID, slices.Clone(scanner.Bytes())
				}
				continue
			}
			// Sent while Claude writes its reply, or just as it goes idle: the
			// reply ends with a result of its own, and the message runs after.
			if held != "" && (pending == "write" || pending == "late") {
				result(held)
				if pending == "late" {
					state("idle")
					state("running")
				}
				_ = encoder.Encode(json.RawMessage(scanner.Bytes()))
				say(frame.UUID, " then "+prompt)
				result(frame.UUID)
				state("idle")
				held, pending = "", ""
				continue
			}
			_ = encoder.Encode(json.RawMessage(scanner.Bytes()))
			if prompt == "handoff-check" {
				if !hasHook {
					os.Exit(18)
				}
				for i := 0; i < 2; i++ {
					_ = encoder.Encode(map[string]any{"type": "control_request", "request_id": "callback", "request": map[string]any{"subtype": "hook_callback", "callback_id": "prompt-context", "input": map[string]string{"session_id": session, "hook_event_name": "UserPromptSubmit"}}})
					if !scanner.Scan() {
						os.Exit(19)
					}
					var answer struct {
						Response struct {
							Response struct {
								HookSpecificOutput struct{ HookEventName, AdditionalContext string }
							}
						}
					}
					if json.Unmarshal(scanner.Bytes(), &answer) != nil {
						os.Exit(20)
					}
					got := answer.Response.Response.HookSpecificOutput
					if i == 0 && (got.HookEventName != "UserPromptSubmit" || got.AdditionalContext != "private-note") || i == 1 && got.AdditionalContext != "" {
						os.Exit(21)
					}
				}
			}
			// A message written while "hold" runs joins that turn, which ends
			// on hold's own result, as Claude folds a mid-turn message in.
			if held != "" {
				_ = encoder.Encode(map[string]any{"type": "assistant", "session_id": session, "message": map[string]any{"id": frame.UUID, "content": []map[string]string{{"type": "text", "text": " also " + prompt}}}})
				_ = encoder.Encode(map[string]any{"type": "result", "subtype": "success", "session_id": session, "user_message_uuid": held})
				_ = encoder.Encode(map[string]any{"type": "system", "subtype": "session_state_changed", "state": "idle"})
				held = ""
				continue
			}
			if prompt == "write" || prompt == "late" {
				held, pending = frame.UUID, prompt
				state("running")
				say(held, "reply")
				continue
			}
			if prompt == "busy" || prompt == "begun" {
				busy, begun = frame.UUID, prompt == "begun"
				state("running")
				say(busy, "working")
				continue
			}
			// Folded into a turn Claude was on, as one result names them both.
			if prompt == "folded" {
				say(frame.UUID, "both")
				result("another", frame.UUID)
				state("idle")
				continue
			}
			pending = frame.UUID
			if prompt == "hold" {
				held = frame.UUID
				_ = encoder.Encode(map[string]any{"type": "assistant", "session_id": session, "message": map[string]any{"id": held, "content": []map[string]string{{"type": "text", "text": "working"}}}})
				continue
			}
			if prompt == "die" {
				os.Exit(17)
			}
			if prompt == "stop" {
				_ = encoder.Encode(map[string]any{"type": "assistant", "session_id": session, "message": map[string]any{"id": pending, "content": []map[string]string{{"type": "text", "text": "started"}}}})
				continue
			}
			_ = encoder.Encode(map[string]any{"type": "assistant", "session_id": session, "message": map[string]any{"id": pending, "model": "sonnet", "content": []map[string]string{{"type": "text", "text": "hello"}}, "usage": map[string]int{"input_tokens": 15}}})
			_ = encoder.Encode(map[string]any{"type": "result", "subtype": "success", "session_id": session, "user_message_uuid": pending, "usage": map[string]int{"input_tokens": 15, "output_tokens": 2}})
			_ = encoder.Encode(map[string]any{"type": "system", "subtype": "session_state_changed", "state": "idle"})
		}
	}
}

func directTestRunner(t *testing.T) *runner {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	r := &runner{deps: agent.Dependencies{Root: root, Context: t.Context(), Env: []string{"REPOGO_FAKE_CLAUDE_RUNNER=1"}, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, executable: func() string { return executable }, home: root,
		adopt: func(string, string) {}}
	t.Cleanup(r.Close)
	return r
}

func TestDirectEnvironmentPreservesConfigDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name, inherited, root, injected, want string
	}{
		{name: "default"},
		{name: "explicit", inherited: "/custom/config", want: "/custom/config"},
		{name: "injected", injected: "/injected/config", want: "/injected/config"},
		{name: "isolated", inherited: "/custom/config", root: "/test", want: "/test/claude"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CLAUDE_CONFIG_DIR", tc.inherited)
			r := &runner{home: "/test/claude", deps: agent.Dependencies{Root: tc.root}}
			if tc.injected != "" {
				r.deps.Env = []string{"CLAUDE_CONFIG_DIR=" + tc.injected}
			}
			var got string
			for _, entry := range r.environment() {
				if value, ok := strings.CutPrefix(entry, "CLAUDE_CONFIG_DIR="); ok {
					got = value
				}
			}
			if got != tc.want {
				t.Fatalf("config directory = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestDirectEnvironmentAsksForSessionState(t *testing.T) {
	r := &runner{home: "/test/claude"}
	if !slices.Contains(r.environment(), "CLAUDE_CODE_EMIT_SESSION_STATE_EVENTS=1") {
		t.Fatal("Claude would never report its own turns running")
	}
}

func TestDirectRunnerReuseAndResume(t *testing.T) {
	r := directTestRunner(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: "hello", Config: agent.TurnConfig{Model: "sonnet", ReasoningLevel: "high", PermissionMode: agent.PermissionApprovalRequired}}
	var text strings.Builder
	turnIO := agent.TurnIO{TurnID: "turn-1", Emit: func(e agent.Event) { text.WriteString(e.Text) }, Session: func(id, _ string) error { req.SessionID = id; return nil }}
	first, err := r.Send(ctx, req, turnIO)
	if err != nil {
		t.Fatal(err)
	}
	if text.String() != "hello" || first.SessionID == "" || first.Usage.InputTokens != 15 {
		t.Fatalf("first result %#v, text %q", first, text.String())
	}
	req.ChatID = agent.ChatID(agent.KindClaude, first.SessionID)
	session, _ := r.pool.Get(req.ChatID)
	r.pool.Release(req.ChatID, session)
	second, err := r.Send(ctx, req, turnIO)
	if err != nil || second.SessionID != first.SessionID {
		t.Fatalf("second %#v: %v", second, err)
	}
	reused, _ := r.pool.Get(req.ChatID)
	r.pool.Release(req.ChatID, reused)
	if reused != session {
		t.Fatal("did not reuse process")
	}
	r.Close()
	third, err := r.Send(ctx, req, turnIO)
	if err != nil || third.SessionID != first.SessionID {
		t.Fatalf("resume %#v: %v", third, err)
	}
}

// Picking the default model after another sends no model, so a live session
// set off the default is moved back, once.
func TestUnsetModelMovesLiveSessionBackToDefault(t *testing.T) {
	r := directTestRunner(t)
	models := filepath.Join(t.TempDir(), "models")
	r.deps.Env = append(r.deps.Env, "REPOGO_FAKE_CLAUDE_MODELS="+models)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: "hello", Config: agent.TurnConfig{Model: "sonnet"}}
	turnIO := agent.TurnIO{TurnID: "turn", Emit: func(agent.Event) {}, Session: func(id, _ string) error { req.SessionID = id; return nil }}
	for _, model := range []string{"sonnet", "", ""} {
		req.Config.Model = model
		result, err := r.Send(ctx, req, turnIO)
		if err != nil {
			t.Fatal(err)
		}
		req.ChatID = agent.ChatID(agent.KindClaude, result.SessionID)
	}
	got, _ := os.ReadFile(models)
	if string(got) != "sonnet\ndefault\n" {
		t.Fatalf("set_model calls %q, want sonnet then default once", got)
	}
}

// A changed system prompt waits for background work, rather than refusing
// the turn or restarting the process under the work.
func TestBusySessionKeepsItsSetupUntilIdle(t *testing.T) {
	r := directTestRunner(t)
	instructions := "first"
	r.deps.Instructions = func(agent.TurnRequest) string { return instructions }
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: "hello"}
	turnIO := agent.TurnIO{TurnID: "turn", Emit: func(agent.Event) {}, Session: func(id, _ string) error { req.SessionID = id; return nil }}
	first, err := r.Send(ctx, req, turnIO)
	if err != nil {
		t.Fatal(err)
	}
	req.ChatID = agent.ChatID(agent.KindClaude, first.SessionID)
	session, _ := r.pool.Get(req.ChatID)
	r.pool.Release(req.ChatID, session)
	feed(t, session, `{"type":"system","subtype":"task_started","task_id":"shell","task_type":"local_bash","is_backgrounded":true}`)

	instructions = "second"
	if _, err := r.Send(ctx, req, turnIO); err != nil {
		t.Fatalf("busy session refused the turn: %v", err)
	}
	kept, _ := r.pool.Get(req.ChatID)
	r.pool.Release(req.ChatID, kept)
	if kept != session {
		t.Fatal("restarted the process under its background work")
	}

	feed(t, session, `{"type":"system","subtype":"task_updated","task_id":"shell","patch":{"status":"completed"}}`)
	if _, err := r.Send(ctx, req, turnIO); err != nil {
		t.Fatal(err)
	}
	restarted, _ := r.pool.Get(req.ChatID)
	r.pool.Release(req.ChatID, restarted)
	if restarted == session {
		t.Fatal("kept the old setup after the work ended")
	}
}

func TestDirectRunnerStopAndProcessDeath(t *testing.T) {
	for _, prompt := range []string{"stop", "die"} {
		t.Run(prompt, func(t *testing.T) {
			r := directTestRunner(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			events := agent.TurnIO{TurnID: "turn", Emit: func(e agent.Event) {
				if e.Text == "started" {
					cancel()
				}
			}}
			result, err := r.Send(ctx, agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: prompt}, events)
			if err == nil {
				t.Fatal("expected stopped/dead error")
			}
			if prompt == "stop" && result.StopReason != "cancelled" {
				t.Fatal(result)
			}
			if prompt == "die" && !strings.Contains(err.Error(), "17") {
				t.Fatal(err)
			}
		})
	}
}

// A turn Claude starts by itself after the host's turn ended, when a
// background task finishes, goes to the Manager and runs as the host's own.
func TestClaudesOwnTurnIsAdoptedAndJoined(t *testing.T) {
	r := directTestRunner(t)
	adopted := make(chan string, 1)
	r.adopt = func(chatID, _ string) { adopted <- chatID }
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := r.Send(ctx, agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: "hello"}, agent.TurnIO{TurnID: "turn", Emit: func(agent.Event) {}})
	if err != nil {
		t.Fatal(err)
	}
	chatID := agent.ChatID(agent.KindClaude, result.SessionID)
	s, _ := r.pool.Get(chatID)
	r.pool.Release(chatID, s)
	// The fake's idle after its result would clear the running fed below if it
	// landed later, and join would find no turn to bind.
	testwait.For(t, "the turn's idle", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.owedIdle == 0 })

	join := func(ctx context.Context, text *strings.Builder) <-chan error {
		done := make(chan error, 1)
		feed(t, s, `{"type":"system","subtype":"session_state_changed","state":"running"}`)
		if got := <-adopted; got != chatID {
			t.Fatalf("adopted %q, want %q", got, chatID)
		}
		go func() {
			_, err := r.Join(ctx, chatID, agent.TurnIO{TurnID: "own", Emit: func(e agent.Event) { text.WriteString(e.Text) }})
			done <- err
		}()
		testwait.For(t, "the turn to bind", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.io != nil })
		return done
	}

	var text strings.Builder
	done := join(ctx, &text)
	feed(t, s, `{"type":"assistant","message":{"id":"reply","content":[{"type":"text","text":"task done"}]}}`)
	feed(t, s, `{"type":"result","subtype":"success","origin":{"kind":"task-notification"}}`)
	if err := <-done; err != nil || text.String() != "task done" {
		t.Fatalf("joined turn: %q, %v", text.String(), err)
	}
	feed(t, s, `{"type":"system","subtype":"session_state_changed","state":"idle"}`)

	stopCtx, stop := context.WithCancel(ctx)
	done = join(stopCtx, &strings.Builder{})
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped joined turn: %v", err)
	}
}

// Claude can take up a queued task notification right after the host's turn
// ends, with no idle between; that turn is adopted and stoppable too.
func TestOwnTurnWithoutIdleIsAdopted(t *testing.T) {
	r := directTestRunner(t)
	adopted := make(chan string, 2)
	r.adopt = func(chatID, _ string) { adopted <- chatID }
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	result, err := r.Send(ctx, agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: "hello"}, agent.TurnIO{TurnID: "turn", Emit: func(agent.Event) {}})
	if err != nil {
		t.Fatal(err)
	}
	chatID := agent.ChatID(agent.KindClaude, result.SessionID)
	s, _ := r.pool.Get(chatID)
	r.pool.Release(chatID, s)
	// The fake's idle after its result would clear working if it landed later.
	testwait.For(t, "the turn's idle", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.owedIdle == 0 })
	s.mu.Lock()
	s.working = true
	s.mu.Unlock()

	feed(t, s, `{"type":"user","origin":{"kind":"task-notification"},"message":{"role":"user","content":[{"type":"text","text":"<task-notification>"}]}}`)
	if got := <-adopted; got != chatID {
		t.Fatalf("adopted %q, want %q", got, chatID)
	}
	feed(t, s, `{"type":"stream_event","event":{"type":"message_start"}}`)
	if len(adopted) != 0 {
		t.Fatal("adopted the same turn twice")
	}
	stopCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		_, err := r.Join(stopCtx, chatID, agent.TurnIO{TurnID: "own", Emit: func(agent.Event) {}})
		done <- err
	}()
	testwait.For(t, "the turn to bind", func() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.io != nil })
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("stopped joined turn: %v", err)
	}
}

func boundSession(t *testing.T) (*liveSession, *[]agent.Event, <-chan turnOutcome) {
	t.Helper()
	s := newLiveSession("session", t.TempDir())
	events := []agent.Event{}
	s.io = &agent.TurnIO{TurnID: "turn", Emit: func(e agent.Event) { events = append(events, e) }}
	s.outcome = make(chan turnOutcome, 1)
	s.blocks = map[string]map[int]*streamBlock{}
	s.calls = map[string]string{}
	s.seenResults = map[string]bool{}
	s.promptSent = true
	s.promptID = "prompt"
	return s, &events, s.outcome
}

func feed(t *testing.T, s *liveSession, raw string) {
	t.Helper()
	var m claudecode.Message
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		t.Fatal(err)
	}
	s.handleMessage(m)
}

func TestBackgroundSubagentHoldsUntilFollowup(t *testing.T) {
	s, _, outcome := boundSession(t)
	feed(t, s, `{"type":"system","subtype":"task_started","task_id":"child","subagent_type":"Explore","tool_use_id":"tool"}`)
	feed(t, s, `{"type":"result","subtype":"success"}`)
	select {
	case <-outcome:
		t.Fatal("ended while subagent running")
	default:
	}
	feed(t, s, `{"type":"system","subtype":"task_notification","task_id":"child","status":"completed"}`)
	select {
	case <-outcome:
		t.Fatal("notification ended turn before summary")
	default:
	}
	feed(t, s, `{"type":"assistant","message":{"id":"summary","content":[{"type":"text","text":"summary"}]}}`)
	feed(t, s, `{"type":"result","subtype":"success"}`)
	select {
	case got := <-outcome:
		if got.err != nil {
			t.Fatal(got.err)
		}
	default:
		t.Fatal("followup did not settle")
	}
}

func TestStreamSnapshotDedupAndSubagentFiltering(t *testing.T) {
	s, events, _ := boundSession(t)
	raw, err := os.ReadFile(filepath.Join("testdata", "stream-json-sdk-0.3.284.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		feed(t, s, line)
	}
	var text strings.Builder
	for _, event := range *events {
		text.WriteString(event.Text)
	}
	if text.String() != "hello" {
		t.Fatalf("text duplicated or child leaked: %q", text.String())
	}
}

func TestTrailingIdleDoesNotFailNextPrompt(t *testing.T) {
	s, _, outcome := boundSession(t)
	s.promptEchoed = true
	s.owedIdle = 1
	feed(t, s, `{"type":"system","subtype":"session_state_changed","state":"idle"}`)
	select {
	case <-outcome:
		t.Fatal("trailing idle settled next turn")
	default:
	}
	feed(t, s, `{"type":"result","subtype":"success"}`)
	select {
	case <-outcome:
	default:
		t.Fatal("result did not settle")
	}
}

func TestBackgroundShellRetainsSessionWithoutHoldingTurn(t *testing.T) {
	s, _, outcome := boundSession(t)
	feed(t, s, `{"type":"system","subtype":"task_started","task_id":"shell","task_type":"local_bash","is_backgrounded":true}`)
	feed(t, s, `{"type":"result","subtype":"success"}`)
	select {
	case <-outcome:
	default:
		t.Fatal("shell held the turn")
	}
	s.io = nil
	if !s.busyLocked() {
		t.Fatal("background process is reapable")
	}
	feed(t, s, `{"type":"system","subtype":"task_updated","task_id":"shell","patch":{"status":"completed"}}`)
	if s.busyLocked() {
		t.Fatal("completed shell retained session")
	}
}

func TestBlockSnapshotsCanShareMessageID(t *testing.T) {
	s, events, _ := boundSession(t)
	feed(t, s, `{"type":"assistant","uuid":"a","message":{"id":"same","content":[{"type":"thinking","thinking":"thinking"}]}}`)
	feed(t, s, `{"type":"assistant","uuid":"b","message":{"id":"same","content":[{"type":"text","text":"first"}]}}`)
	feed(t, s, `{"type":"assistant","uuid":"c","message":{"id":"same","content":[{"type":"text","text":"second"}]}}`)
	if len(*events) != 3 || (*events)[1].Text != "first" || (*events)[2].Text != "second" {
		t.Fatal(*events)
	}
}

func TestStreamedToolCallCarriesItsWholeInput(t *testing.T) {
	s, events, _ := boundSession(t)
	feed(t, s, `{"type":"stream_event","event":{"type":"message_start","message":{"id":"m"}}}`)
	feed(t, s, `{"type":"stream_event","event":{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_1","name":"Agent","input":{}}}}`)
	feed(t, s, `{"type":"assistant","uuid":"a","message":{"id":"m","content":[{"type":"tool_use","id":"toolu_1","name":"Agent","input":{"description":"Explore RPC handling","subagent_type":"Explore"}}]}}`)
	if len(*events) != 1 || (*events)[0].Tool == nil {
		t.Fatalf("want one tool call, got %+v", *events)
	}
	if got := string((*events)[0].Tool.Input); got != `{"description":"Explore RPC handling","subagent_type":"Explore"}` {
		t.Fatalf("input = %s", got)
	}
}

func TestAutonomousResultCannotSettleUserTurn(t *testing.T) {
	s, _, outcome := boundSession(t)
	feed(t, s, `{"type":"result","is_error":true,"origin":{"kind":"peer"},"errors":["unrelated error"],"num_turns":1}`)
	select {
	case <-outcome:
		t.Fatal("unrelated result settled user turn")
	default:
	}
	feed(t, s, `{"type":"system","subtype":"task_started","task_id":"child","subagent_type":"Explore"}`)
	feed(t, s, `{"type":"result","subtype":"success"}`)
	feed(t, s, `{"type":"system","subtype":"task_notification","task_id":"child","status":"completed"}`)
	feed(t, s, `{"type":"result","origin":{"kind":"task-notification"},"num_turns":0}`)
	select {
	case <-outcome:
		t.Fatal("placeholder settled before summary")
	default:
	}
	feed(t, s, `{"type":"result","origin":{"kind":"task-notification"},"num_turns":1}`)
	select {
	case result := <-outcome:
		if result.err != nil {
			t.Fatal(result.err)
		}
	default:
		t.Fatal("summary did not settle")
	}
}

func TestDirectRefusesChangedSessionIdentity(t *testing.T) {
	s, _, outcome := boundSession(t)
	feed(t, s, `{"type":"assistant","session_id":"wrong","message":{"content":[]}}`)
	select {
	case result := <-outcome:
		if result.err == nil {
			t.Fatal("accepted another transcript")
		}
	default:
		t.Fatal("identity mismatch ignored")
	}
}

func TestProviderRunsClaudeDirectly(t *testing.T) {
	binary, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p := New(agent.Dependencies{
		Root: t.TempDir(), Context: t.Context(),
		Env: []string{"REPOGO_FAKE_CLAUDE_RUNNER=1"},
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	defer p.Close()
	p.runner.executable = func() string { return binary }
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var text strings.Builder
	result, err := p.Send(ctx, agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: "hello"},
		agent.TurnIO{TurnID: "turn", Emit: func(e agent.Event) { text.WriteString(e.Text) }})
	if err != nil {
		t.Fatal(err)
	}
	if result.SessionID == "" || text.String() != "hello" {
		t.Fatalf("result %#v, text %q", result, text.String())
	}
}

func TestFreshSessionReportsIDBeforeDispatch(t *testing.T) {
	r := directTestRunner(t)
	path := filepath.Join(t.TempDir(), "args")
	r.deps.Env = append(r.deps.Env, "REPOGO_FAKE_CLAUDE_ARGS="+path)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req := agent.TurnRequest{Agent: r.Kind(), Cwd: t.TempDir(), ChatID: "new", Prompt: "hello"}
	var reported string
	result, err := r.Send(ctx, req, agent.TurnIO{TurnID: "turn", Emit: func(agent.Event) {}, Session: func(id, _ string) error {
		if reported == "" {
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				return errors.New("CLI started before session report")
			}
			reported = id
		}
		return nil
	}})
	if err != nil || reported == "" || result.SessionID != reported {
		t.Fatalf("fresh session: %+v %v", result, err)
	}
	args, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(args), "--session-id "+reported) || strings.Contains(string(args), "--resume") {
		t.Fatalf("unexpected arguments %q: %v", args, err)
	}
}

// A turn waits only for the subagents it started, so what an earlier turn or
// a workflow left running is told apart here, and a shell never counts.
func TestDelegatingOutlivesItsTurn(t *testing.T) {
	s, _, _ := boundSession(t)
	feed(t, s, `{"type":"system","subtype":"task_started","task_id":"shell","task_type":"local_bash","is_backgrounded":true}`)
	feed(t, s, `{"type":"system","subtype":"task_progress","task_id":"unknown"}`)
	if s.delegating() {
		t.Fatal("a background shell or a task never seen to start counts")
	}
	for id, kind := range map[string]string{
		"child": `"task_type":"local_agent","subagent_type":"Explore"`, "flow": `"task_type":"local_workflow"`,
	} {
		feed(t, s, `{"type":"system","subtype":"task_started","task_id":"`+id+`",`+kind+`,"is_backgrounded":true}`)
		s.mu.Lock()
		s.io.TurnID = "a later turn"
		waits := s.awaitingSubagentsLocked()
		s.mu.Unlock()
		if waits || !s.delegating() {
			t.Fatalf("%s: turn waits %v, delegating %v", id, waits, s.delegating())
		}
		feed(t, s, `{"type":"system","subtype":"task_notification","task_id":"`+id+`","status":"killed"}`)
		if s.delegating() {
			t.Fatalf("%s: still delegating once stopped", id)
		}
		s.mu.Lock()
		s.io.TurnID = "turn"
		s.mu.Unlock()
	}
}
