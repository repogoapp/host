package acp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
)

// shipped is a runner for a shipped agent, the fake one, configured by cfg.
func shipped(t *testing.T, cfg Config, env ...string) (*Provider, string) {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	cfg.Kind, cfg.Name, cfg.Home = "shipped", "Shipped", "shipped"
	cfg.Find = func(cwd string) (Launch, error) {
		return Launch{ID: "shipped", Name: "Shipped", Command: executable,
			Dir: filepath.Dir(executable), Project: cwd, Fingerprint: executable}, nil
	}
	p := NewWith(agent.Dependencies{Root: t.TempDir(), Context: t.Context(), Env: append([]string{"REPOGO_FAKE_ACP=1"}, env...),
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}, cfg)
	t.Cleanup(p.Close)
	return p, dir
}

// A turn's config reaches the session as the options its Settings names.
func TestSettingsSetTheSessionsOptions(t *testing.T) {
	p, dir := shipped(t, Config{Settings: func(c agent.TurnConfig) map[string][]string {
		return map[string][]string{"mode": {c.Mode, "default"}, "missing": {"x"}}
	}}, "REPOGO_FAKE_ACP_MODES=1")
	first := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "mode", Config: agent.TurnConfig{Mode: "plan"}}, allowAll)
	if first.err != nil || first.text != "plan" {
		t.Fatalf("plan: %v %q", first.err, first.text)
	}
	// A value the agent doesn't offer falls back to the next one wanted.
	odd := send(t, p, agent.TurnRequest{Cwd: dir, SessionID: first.chat, Prompt: "mode", Config: agent.TurnConfig{Mode: "yolo"}}, allowAll)
	if odd.err != nil || odd.text != "default" {
		t.Fatalf("unoffered: %v %q", odd.err, odd.text)
	}
}

// A turn's config reaches an agent that offers session modes as its Mode.
func TestModeSetsTheSessionsMode(t *testing.T) {
	p, dir := shipped(t, Config{Mode: func(c agent.TurnConfig) string { return c.Mode }}, "REPOGO_FAKE_ACP_SESSION_MODES=1")
	first := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "mode", Config: agent.TurnConfig{Mode: "plan"}}, allowAll)
	if first.err != nil || first.text != "plan" {
		t.Fatalf("plan: %v %q", first.err, first.text)
	}
	// A mode the session doesn't offer leaves it where it was.
	odd := send(t, p, agent.TurnRequest{Cwd: dir, SessionID: first.chat, Prompt: "mode", Config: agent.TurnConfig{Mode: "yolo"}}, allowAll)
	if odd.err != nil || odd.text != "plan" {
		t.Fatalf("unoffered: %v %q", odd.err, odd.text)
	}
	back := send(t, p, agent.TurnRequest{Cwd: dir, SessionID: first.chat, Prompt: "mode", Config: agent.TurnConfig{Mode: "default"}}, allowAll)
	if back.err != nil || back.text != "default" {
		t.Fatalf("default: %v %q", back.err, back.text)
	}
	// A session that lists no modes is still switched.
	p, dir = shipped(t, Config{Mode: func(c agent.TurnConfig) string { return c.Mode }}, "REPOGO_FAKE_ACP_SESSION_MODES=unlisted")
	if got := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "mode", Config: agent.TurnConfig{Mode: "plan"}}, allowAll); got.err != nil || got.text != "plan" {
		t.Fatalf("unlisted: %v %q", got.err, got.text)
	}
}

// A tool the Config allows runs without asking the phone.
func TestAllowedToolsRunUnasked(t *testing.T) {
	p, dir := shipped(t, Config{Allows: func(agent.TurnConfig, string) bool { return true }})
	got := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "tool"}, allowAll)
	if got.err != nil || len(got.asked) != 0 || got.text != "rolled" {
		t.Fatalf("err %v asked %+v text %q", got.err, got.asked, got.text)
	}
}

// A message sent during a turn joins it: the turn lasts until the steered
// prompt's answer, and its history has the message where it was sent.
func TestSteerJoinsTheRunningTurn(t *testing.T) {
	p, dir := shipped(t, Config{Steers: true})
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	var mu sync.Mutex
	var text strings.Builder
	var chat string
	started := make(chan struct{})
	var once sync.Once
	var read []string
	io := agent.TurnIO{TurnID: "turn-steer",
		Read: func(id string) { read = append(read, id) },
		Emit: func(e agent.Event) {
			mu.Lock()
			defer mu.Unlock()
			if e.Kind == agent.EventText {
				text.WriteString(e.Text)
				once.Do(func() { close(started) })
			}
		},
		Session: func(id, _ string) error { mu.Lock(); chat = id; mu.Unlock(); return nil },
		Ask:     func(context.Context, agent.Approval) (json.RawMessage, error) { return nil, nil },
	}
	type outcome struct {
		result agent.Result
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		r, err := p.Send(ctx, agent.TurnRequest{Cwd: dir, Prompt: "steer"}, io)
		done <- outcome{r, err}
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("the turn never started")
	}
	mu.Lock()
	key := agent.ChatID("shipped", chat)
	mu.Unlock()
	if err := p.Steer(ctx, "another-turn", "m1", agent.TurnRequest{ChatID: key, Prompt: "x"}); err == nil {
		t.Fatal("steered a turn that isn't running")
	}
	if err := p.Steer(ctx, "turn-steer", "m2", agent.TurnRequest{ChatID: key, Prompt: "this"}); err != nil {
		t.Fatal(err)
	}
	if len(read) != 1 || read[0] != "m2" {
		t.Fatalf("read %v, want the message that was sent", read)
	}
	got := <-done
	if got.err != nil || got.result.StopReason != stopEndTurn || text.String() != "counting then this" {
		t.Fatalf("err %v stop %q text %q", got.err, got.result.StopReason, text.String())
	}
	history := strings.Join(kinds(history(t, p, chat)), " | ")
	if history != "turn_started: | user_message:steer | text:counting | user_message:this | text: then this | turn_finished:" {
		t.Fatalf("history %s", history)
	}
	// Once the turn is over a steer is refused, so it is sent as a turn.
	if err := p.Steer(ctx, "turn-steer", "m3", agent.TurnRequest{ChatID: key, Prompt: "late"}); err == nil {
		t.Fatal("steered a finished turn")
	}
}

// Without Steers a message during a turn is refused, and queues instead.
func TestAgentsThatDontSteerRefuse(t *testing.T) {
	p, _ := shipped(t, Config{})
	if err := p.Steer(t.Context(), "t", "m1", agent.TurnRequest{ChatID: "c", Prompt: "x"}); err == nil {
		t.Fatal("steer accepted")
	}
}

// An edit whose title climbs out of the folder is named by its file.
func TestEditsAreNamedByTheirFile(t *testing.T) {
	st := toolState{title: "File ../../../../tmp/work/hi.txt", kind: "edit", path: "/tmp/work/hi.txt"}
	if got := st.label("/tmp/work"); got != "Edit hi.txt" {
		t.Fatalf("label %q", got)
	}
	st = toolState{title: "Write notes", kind: "edit", path: "/tmp/work/hi.txt"}
	if got := st.label("/tmp/work"); got != "Write notes" {
		t.Fatalf("label %q", got)
	}
}

// The agent's name for a chat titles it once; a rename stays the user's.
func TestTheAgentsTitleNamesTheChatOnce(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root)
	first := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "hello"}, allowAll)
	metas, _ := p.Sessions().List()
	if first.err != nil || len(metas) != 1 || metas[0].Title != "Greeting" {
		t.Fatalf("err %v metas %+v", first.err, metas)
	}
	if err := p.sessions.Rename(metas[0], "Mine"); err != nil {
		t.Fatal(err)
	}
	send(t, p, agent.TurnRequest{Cwd: dir, SessionID: first.chat, Prompt: "hello"}, allowAll)
	if metas, _ = p.Sessions().List(); metas[0].Title != "Mine" {
		t.Fatalf("title %q", metas[0].Title)
	}
}

// A turn sent to a session the agent ran on its own adopts it under the
// agent's id and reopens it; links name it as its own chat.
func TestAdoptedSessionsAreReopened(t *testing.T) {
	p, dir := shipped(t, Config{}, "REPOGO_FAKE_ACP_LOAD=1")
	// The folder is the test's, known once the runner exists.
	p.cfg.Adopt = func(session string) (string, bool) { return dir, session == "outside" }
	got := send(t, p, agent.TurnRequest{Cwd: dir, SessionID: "outside", Prompt: "hello"}, allowAll)
	if got.err != nil || got.chat != "outside" || got.text != "Hello" {
		t.Fatalf("err %v chat %q text %q", got.err, got.chat, got.text)
	}
	if l := p.Chats().Links()["outside"]; l.Chat != "outside" {
		t.Fatalf("links %+v", p.Chats().Links())
	}
	if bad := send(t, p, agent.TurnRequest{Cwd: dir, SessionID: "unknown", Prompt: "hello"}, allowAll); bad.err == nil {
		t.Fatal("an unknown chat was adopted")
	}
}

// A turn its Trust refuses is still in the chat's history, as the message
// sent and a failed turn whose reason the phone shows; the agent never runs.
func TestARefusedTrustRecordsTheReason(t *testing.T) {
	refused := errors.New("starts there only once you trust the folder")
	p, dir := shipped(t, Config{Trust: func(context.Context, string, string, agent.TurnIO) error { return refused }})
	got := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "hello"}, allowAll)
	if !errors.Is(got.err, refused) || got.text != "" || got.chat == "" {
		t.Fatalf("err %v text %q chat %q", got.err, got.text, got.chat)
	}
	events, err := readEvents(p.sessions.path(got.chat))
	if err != nil {
		t.Fatal(err)
	}
	var kinds []agent.EventKind
	for _, e := range events {
		kinds = append(kinds, e.Kind)
	}
	last := events[len(events)-1]
	if !slices.Contains(kinds, agent.EventUserMessage) || last.Kind != agent.EventTurnFailed || last.Error != refused.Error() {
		t.Fatalf("history %v, last %+v", kinds, last)
	}
}

// A result the agent's record hasn't yet waits for it, and reaches the
// transcript before the turn ends.
func TestOutputCompletesResultsFromTheAgentsRecord(t *testing.T) {
	var mu sync.Mutex
	asked := 0
	p, dir := shipped(t, Config{Output: func(session, tool string, input json.RawMessage, sent string) (string, bool) {
		mu.Lock()
		defer mu.Unlock()
		asked++
		if session == "" || sent != "4" || string(input) != `{"count":2}` {
			return "", false
		}
		return "four, from the record", asked > 2
	}})
	got := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "tool"}, allowAll)
	if got.err != nil {
		t.Fatal(got.err)
	}
	var result *agent.ToolCall
	for _, e := range history(t, p, got.chat) {
		if e.Kind == agent.EventToolResult {
			result = e.Tool
		}
	}
	if result == nil || result.Output != "four, from the record" {
		t.Fatalf("result %+v", result)
	}
}
