package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/testwait"
)

// A turn is timed from its Start drop to its Stop drop; whole seconds there
// made the app read up to a second longer than the CLI's own "Cooked for".
func TestParseDropKeepsMilliseconds(t *testing.T) {
	d := drop{Agent: "claude", Event: "Stop", AtMs: 1790210782641, Payload: json.RawMessage(`{"session_id":"s1","cwd":"/tmp"}`)}
	n, ok := parseDrop(d, []Provider{testHooks{}})
	if !ok {
		t.Fatal("drop rejected")
	}
	if want := time.UnixMilli(1790210782641); !n.At.Equal(want) {
		t.Fatalf("At = %v, want %v", n.At.UnixMilli(), want.UnixMilli())
	}
}

// The script itself, run by sh as the agent runs it: the drop it writes must
// carry a millisecond stamp and be named by it.
func TestHelperWritesMilliseconds(t *testing.T) {
	dir := t.TempDir()
	drops := filepath.Join(dir, "notify")
	script := filepath.Join(dir, "repogo-notify")
	if err := os.WriteFile(script, []byte(helperScript(drops)), 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", script, "claude", "Stop", `{"session_id":"s1"}`)
	before := time.Now()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("helper failed: %v\n%s", err, out)
	}
	after := time.Now()

	entries, err := os.ReadDir(drops)
	if err != nil || len(entries) != 1 {
		t.Fatalf("want one drop, got %v (%v)", entries, err)
	}
	name := entries[0].Name()
	raw, err := os.ReadFile(filepath.Join(drops, name))
	if err != nil {
		t.Fatal(err)
	}
	var d drop
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatalf("drop is not JSON: %v\n%s", err, raw)
	}
	// A date without %N falls back to whole seconds; bound the stamp either way.
	if d.AtMs < before.Truncate(time.Second).UnixMilli() || d.AtMs > after.UnixMilli() {
		t.Fatalf("at_ms %d outside [%d, %d]", d.AtMs, before.UnixMilli(), after.UnixMilli())
	}
	if !strings.HasPrefix(name, fmt.Sprint(d.AtMs)+"-") {
		t.Fatalf("drop %q is not named by its stamp %d", name, d.AtMs)
	}
}

// Grok runs Claude's hooks as well as its own: a Claude hook run by grok
// writes nothing, so a grok session never shows as a Claude chat.
func TestHelperSkipsClaudeHooksGrokRuns(t *testing.T) {
	dir := t.TempDir()
	drops := filepath.Join(dir, "notify")
	script := filepath.Join(dir, "repogo-notify")
	if err := os.WriteFile(script, []byte(helperScript(drops)), 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(agent, marker string) {
		cmd := exec.Command("sh", script, agent, "SessionStart", `{"session_id":"s1"}`)
		cmd.Env = append(os.Environ(), marker)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("helper failed: %v\n%s", err, out)
		}
	}
	// Grok's CLI marks its hooks one way, Cursor's engine (the Grok Build app)
	// another.
	run("claude", "GROK_HOOK_EVENT=session_start")
	run("claude", "CURSOR_VERSION=3.35.11")
	if entries, _ := os.ReadDir(drops); len(entries) != 0 {
		t.Fatalf("grok's run of a Claude hook dropped %v", entries)
	}
	run("grok", "GROK_HOOK_EVENT=session_start")
	if entries, _ := os.ReadDir(drops); len(entries) != 1 {
		t.Fatalf("grok's own hook dropped %v, want one", entries)
	}
}

// A host under REPOGO_HOME reads drops from there, so the installed helper
// must write them there too, even for an agent that never saw the variable.
func TestHelperWritesIntoTheHostsHome(t *testing.T) {
	home := filepath.Join(t.TempDir(), "it's home")
	t.Setenv(apphome.EnvVar, home)
	t.Setenv("HOME", t.TempDir())
	script, err := WriteHelper()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", script, "claude", "Stop", `{"session_id":"s1"}`)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("helper failed: %v\n%s", err, out)
	}
	dir, err := DefaultDir()
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatalf("want one drop in %s, got %v (%v)", dir, entries, err)
	}
}

// The questions a hook asks reach subscribers decoded, empty ones dropped.
func TestParseDropDecodesQuestions(t *testing.T) {
	d := drop{Agent: "claude", Event: "PreToolUse", Payload: json.RawMessage(`{"session_id":"s1",
		"tool_name":"AskUserQuestion","tool_input":{"questions":[{"question":" "},{"question":" Ship it? ","header":"Ship","options":[{"label":"Yes"}]}]}}`)}
	n, ok := parseDrop(d, []Provider{testHooks{}})
	if !ok || !n.AsksQuestion() || n.AsksPermission() {
		t.Fatalf("notice %+v not a question", n)
	}
	if len(n.Questions) != 1 || n.Question() != "Ship it?" || n.Questions[0].ID != "1" || len(n.Questions[0].Options) != 1 {
		t.Fatalf("questions = %+v", n.Questions)
	}
}

// The bus drops a subscriber that falls behind; Follow must come back, or a
// slow relay would silence alerts and Live Activities until the host restarts.
func TestFollowSubscribesAgainAfterBeingDropped(t *testing.T) {
	b, err := NewBridge(t.TempDir(), func(Notice) error { return nil }, func(DisplayFrame) {})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	got := make(chan struct{}, 1)
	go b.Follow(ctx, func(n Notice) {
		switch n.Event {
		case "block":
			<-release
		case "after":
			select {
			case got <- struct{}{}:
			default:
			}
		}
	})

	subscribed := func() bool {
		b.subs.mu.Lock()
		defer b.subs.mu.Unlock()
		return len(b.subs.chs) > 0
	}
	testwait.For(t, "Follow to subscribe", subscribed)
	b.subs.publish(Notice{Event: "block"})
	for range subBuffer + 1 {
		b.subs.publish(Notice{Event: "filler"})
	}
	close(release)

	deadline := time.After(5 * time.Second)
	for {
		b.subs.publish(Notice{Event: "after"})
		select {
		case <-got:
			return
		case <-deadline:
			t.Fatal("no notice reached Follow after it was dropped")
		case <-time.After(10 * time.Millisecond):
		}
	}
}

type testHooks struct{}

func (testHooks) Kind() agent.Kind                                   { return "claude" }
func (testHooks) Status() AgentStatus                                { return AgentStatus{} }
func (testHooks) Ensure(string) (AgentStatus, error)                 { return AgentStatus{}, nil }
func (testHooks) Remove(string) error                                { return nil }
func (testHooks) HookStatus(string, string, string) agent.ChatStatus { return agent.ChatCompleted }
func (testHooks) Displays() bool                                     { return true }

// recordingHooks keeps what HookStatus was asked, to see a payload's fields
// reach it.
type recordingHooks struct {
	testHooks
	asked *[3]string
}

func (h recordingHooks) HookStatus(event, notification, tool string) agent.ChatStatus {
	*h.asked = [3]string{event, notification, tool}
	return agent.ChatWorking
}

// Antigravity spells its fields its own way: its conversation, the tool call
// and the model, and why a Stop stopped.
func TestAntigravityPayloadsAreRead(t *testing.T) {
	var asked [3]string
	hooks := recordingHooks{asked: &asked}
	tool := drop{Agent: "claude", Event: "PreToolUse", Payload: json.RawMessage(`{"conversationId":"c1","cwd":"/w","hookEventName":"PreToolUse","modelName":"gemini-4-neon-high",
		"toolCall":{"id":"call_1","name":"run_command","args":{"CommandLine":"ls"}}}`)}
	n, ok := parseDrop(tool, []Provider{hooks})
	if !ok || n.SessionID != "c1" || n.Cwd != "/w" || n.ToolName != "run_command" || n.ToolUseID != "call_1" ||
		string(n.ToolInput) != `{"CommandLine":"ls"}` || n.Model != "gemini-4-neon-high" || asked[2] != "run_command" {
		t.Fatalf("notice %+v asked %v", n, asked)
	}
	stop := drop{Agent: "claude", Event: "Stop", Payload: json.RawMessage(`{"conversationId":"c1","cwd":"/w","terminationReason":"ERROR","error":"boom"}`)}
	if n, ok := parseDrop(stop, []Provider{hooks}); !ok || n.Error != "boom" || asked[1] != "ERROR" {
		t.Fatalf("stop %+v asked %v", n, asked)
	}
}

// ownerHooks owns turn "mine": a turn the host runs where its hooks can't
// carry REPOGO_ORIGIN.
type ownerHooks struct{ testHooks }

func (ownerHooks) Owns(_, turnID string) bool { return turnID == "mine" }

func TestHookFromAnOwnedTurnIsTheApps(t *testing.T) {
	for turn, want := range map[string]Origin{"mine": OriginApp, "terminal": OriginCLI} {
		d := drop{Agent: "claude", Event: "Stop", Payload: json.RawMessage(`{"session_id":"s1","turn_id":"` + turn + `"}`)}
		n, ok := parseDrop(d, []Provider{ownerHooks{}})
		if !ok || n.Origin != want {
			t.Fatalf("turn %s: origin %q, want %q", turn, n.Origin, want)
		}
		frame, ok := parseDisplay(drop{Agent: "claude", Event: displayEvent,
			Payload: json.RawMessage(`{"session_id":"s1","message_id":"m","turn_id":"` + turn + `"}`)}, []Provider{ownerHooks{}})
		if !ok || frame.Origin != want {
			t.Fatalf("display for turn %s: origin %q, want %q", turn, frame.Origin, want)
		}
	}
}
