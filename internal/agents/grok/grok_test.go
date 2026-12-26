package grok

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/notify"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/shipping"
	"github.com/repogoapp/host/internal/toollabel"
)

func TestTurnConfigBecomesGroksEffortAndMode(t *testing.T) {
	cases := []struct {
		cfg          agent.TurnConfig
		effort, mode string
	}{
		{agent.TurnConfig{}, "", "default"},
		{agent.TurnConfig{ReasoningLevel: "low"}, "low", "default"},
		// Extra High where the model has it, else High.
		{agent.TurnConfig{ReasoningLevel: "max"}, "xhigh high", "default"},
		{agent.TurnConfig{Mode: "plan", ReasoningLevel: "high"}, "high", "plan"},
	}
	for _, c := range cases {
		if got := strings.Join(settings(c.cfg)[categoryEffort], " "); got != c.effort {
			t.Errorf("%+v: effort %q", c.cfg, got)
		}
		if got := mode(c.cfg); got != c.mode {
			t.Errorf("%+v: mode %q", c.cfg, got)
		}
	}
}

func TestPermissionModesDecideWhatRunsUnasked(t *testing.T) {
	ask, edits, full := agent.TurnConfig{}, agent.TurnConfig{PermissionMode: agent.PermissionAutoAcceptEdits}, agent.TurnConfig{PermissionMode: agent.PermissionFullAccess}
	if !allows(ask, "repogo__chats_list") {
		t.Error("RepoGo's own tool asked")
	}
	if allows(ask, "bash") || allows(ask, "search_replace") || allows(ask, "github__create_issue") {
		t.Error("a tool ran unasked by default")
	}
	if !allows(edits, "search_replace") || !allows(edits, "write") || allows(edits, "bash") {
		t.Error("auto-accept edits took the wrong tools")
	}
	if !allows(full, "bash") {
		t.Error("full access asked")
	}
	if got, _ := json.Marshal(rules("Be brief.")); string(got) != `{"rules":"Be brief."}` {
		t.Errorf("rules %s", got)
	}
}

// A call is named by grok's x.ai/tool entry; one through use_tool by the
// MCP tool it runs.
func TestToolsAreNamedFromTheirMeta(t *testing.T) {
	meta := func(name string) json.RawMessage {
		return json.RawMessage(`{"x.ai/tool":{"version":1,"name":"` + name + `","kind":"execute","label":"Run Command"}}`)
	}
	if got := toolName(meta("bash"), json.RawMessage(`{"command":"ls"}`)); got != "bash" {
		t.Errorf("bash: %q", got)
	}
	if got := toolName(meta("use_tool"), json.RawMessage(`{"tool_name":"repogo__chats_list","arguments":{}}`)); got != "repogo__chats_list" {
		t.Errorf("use_tool: %q", got)
	}
	if got := toolName(json.RawMessage(`{"backend":true}`), nil); got != "" {
		t.Errorf("no entry: %q", got)
	}
}

func TestToolCallsReadAsRepoGosLabels(t *testing.T) {
	cases := []struct {
		tool, input string
		kind        toollabel.Kind
		completed   string
	}{
		{"read_file", `{"variant":"ReadFile","target_file":"/w/main.go"}`, toollabel.KindRead, "Read main.go"},
		// A toolset's own name for a tool is read by its variant.
		{"run_terminal_cmd", `{"variant":"Bash","command":"go test ./...","description":"Run the tests"}`, toollabel.KindShell, "Run the tests"},
		{"search_replace", `{"file_path":"/w/a.go","old_string":"a","new_string":"b"}`, toollabel.KindEdit, "Edited a.go"},
		{"grep", `{"pattern":"TODO"}`, toollabel.KindSearch, "Searched TODO"},
		{"web_search", `{"query":"grok build"}`, toollabel.KindWeb, "Searched grok build"},
		{"web_fetch", `{"url":"https://x.ai"}`, toollabel.KindFetch, "Fetched https://x.ai"},
		{"todo_write", `{"todos":[{},{}]}`, toollabel.KindTodo, "Updated 2 todos"},
		{"ask_user_question", `{"questions":[{"header":"Which one?"}]}`, toollabel.KindQuestion, "Answered question"},
		{"repogo__chats_list", `{"tool_name":"repogo__chats_list","arguments":{}}`, toollabel.KindMCP, ""},
	}
	for _, c := range cases {
		l, _, ok := label(c.tool, json.RawMessage(c.input))
		if !ok || l.Kind != c.kind || (c.completed != "" && l.Labels.Completed != c.completed) {
			t.Errorf("%s: %+v", c.tool, l)
		}
	}
}

func TestHooksKeepAFileOfTheirOwn(t *testing.T) {
	home := t.TempDir()
	h := Hooks{Dir: filepath.Join(home, "hooks"), Home: home}
	helper := "/home/u/.repogo/hooks/repogo-notify"
	if st := h.Status(); st.Installed || st.Conflict != "" {
		t.Fatalf("before %+v", st)
	}
	st, err := h.Ensure(helper)
	if err != nil || !st.Installed {
		t.Fatalf("ensure %+v %v", st, err)
	}
	var f struct {
		Hooks map[string][]struct {
			Matcher string           `json:"matcher"`
			Hooks   []map[string]any `json:"hooks"`
		} `json:"hooks"`
	}
	raw, _ := os.ReadFile(h.path())
	if err := json.Unmarshal(raw, &f); err != nil || len(f.Hooks) != len(hookEvents) || f.Hooks["Stop"][0].Hooks[0]["type"] != "command" {
		t.Fatalf("file %s %v", raw, err)
	}
	if err := h.Remove(helper); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(h.path()); !os.IsNotExist(err) {
		t.Fatal("RepoGo's hooks file was left")
	}
	// A repogo.json that isn't RepoGo's is a conflict, left as it was.
	if err := os.WriteFile(h.path(), []byte(`{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"./mine.sh"}]}]}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if st, err := h.Ensure(helper); err != nil || st.Installed || st.Conflict == "" {
		t.Fatalf("someone else's %+v %v", st, err)
	}
	if err := h.Remove(helper); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(h.path()); err != nil {
		t.Fatal("someone else's file was removed")
	}
	// Without grok there is no hooks folder to make.
	missing := Hooks{Dir: filepath.Join(t.TempDir(), "grok", "hooks"), Home: filepath.Join(t.TempDir(), "grok")}
	if st, err := missing.Ensure(helper); err != nil || st.Installed {
		t.Fatalf("%+v %v", st, err)
	}
	if _, err := os.Stat(missing.Dir); !os.IsNotExist(err) {
		t.Fatal("a hooks folder was made without grok")
	}
}

// The hook runs the helper for a terminal's chat, not for one RepoGo runs,
// and prints nothing either way: grok reads output as a decision.
func TestTheHookSkipsRepoGosOwnChats(t *testing.T) {
	dir := t.TempDir()
	helper := filepath.Join(dir, "repogo-notify")
	ran := filepath.Join(dir, "ran")
	if err := os.WriteFile(helper, []byte("#!/bin/sh\necho \"$1 $2\" >> '"+ran+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	run := func(origin string) string {
		cmd := exec.Command("sh", "-c", command(helper, "Stop"))
		cmd.Env = append(os.Environ(), notify.OriginEnv+"="+origin)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	if out := run(string(notify.OriginApp)); out != "" {
		t.Fatalf("printed %q", out)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Fatal("the helper ran for RepoGo's own chat")
	}
	if out := run("cli"); out != "" {
		t.Fatalf("printed %q", out)
	}
	if raw, _ := os.ReadFile(ran); string(raw) != "grok Stop\n" {
		t.Fatalf("ran %q", raw)
	}
}

func TestHookEventsBecomeStatuses(t *testing.T) {
	h := Hooks{}
	for _, c := range []struct {
		event, notification, tool string
		want                      agent.ChatStatus
	}{
		{"UserPromptSubmit", "", "", agent.ChatWorking},
		{"PreToolUse", "", "bash", agent.ChatWorking},
		{"PreToolUse", "", questionTool, agent.ChatAwaitingUser},
		{"Notification", "permission_prompt", "", agent.ChatAwaitingApproval},
		{"Notification", "idle_prompt", "", agent.ChatUnknown},
		{"Stop", "", "", agent.ChatCompleted},
		{"StopFailure", "", "", agent.ChatFailed},
		{"StopCancelled", "", "", agent.ChatInterrupted},
	} {
		if got := h.HookStatus(c.event, c.notification, c.tool); got != c.want {
			t.Errorf("%s %s %s: %v", c.event, c.notification, c.tool, got)
		}
	}
}

// askWith is a turn's io whose trust card answers pick, counting the cards.
func askWith(pick string, asked *int) agent.TurnIO {
	return agent.TurnIO{TurnID: "turn", Ask: func(_ context.Context, a agent.Approval) (json.RawMessage, error) {
		*asked++
		return json.Marshal(pick)
	}}
}

// Trust is kept by the host and starts grok with --trust; Not now stops a
// turn only in a folder whose own config grok would load.
func TestTrustIsKeptByTheHostAndPassedToGrok(t *testing.T) {
	p := New(agent.Dependencies{Root: t.TempDir(), State: t.TempDir()})
	defer p.Close()
	cwd := t.TempDir()
	if m, _ := p.launch(cwd); strings.Join(m.Args, " ") != "agent stdio" {
		t.Fatalf("untrusted args %v", m.Args)
	}
	asked := 0
	if err := p.trust.check(t.Context(), cwd, "chat", askWith(agent.TrustYes, &asked)); err != nil || asked != 1 {
		t.Fatalf("asked %d: %v", asked, err)
	}
	m, _ := p.launch(cwd)
	if strings.Join(m.Args, " ") != "--trust agent stdio" || !strings.HasSuffix(m.Fingerprint, " trusted") {
		t.Fatalf("trusted launch %+v", m)
	}
	if err := p.trust.check(t.Context(), cwd, "chat", askWith("", &asked)); err != nil || asked != 1 {
		t.Fatalf("asked again after a Trust: %d %v", asked, err)
	}

	hooked := t.TempDir()
	if err := os.WriteFile(filepath.Join(hooked, ".mcp.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(projectConfig(hooked), "\n"); !strings.Contains(got, "Loads .mcp.json") {
		t.Fatalf("card list %q", got)
	}
	if err := p.trust.check(t.Context(), hooked, "chat", askWith(agent.TrustNo, &asked)); err == nil || !strings.Contains(err.Error(), "once you trust the folder") {
		t.Fatalf("a folder with MCP servers ran after Not now: %v", err)
	}
	if err := p.trust.check(t.Context(), t.TempDir(), "chat", askWith(agent.TrustNo, &asked)); err != nil {
		t.Fatalf("an empty folder was stopped: %v", err)
	}
}

// writeSession lays out one of grok's sessions as grok keeps them.
func writeSession(t *testing.T, home, cwd, id string, lines ...string) string {
	t.Helper()
	dir := filepath.Join(home, "sessions", strings.ReplaceAll(cwd, "/", "%2F"), id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	summary := `{"info":{"id":"` + id + `","cwd":"` + cwd + `"},"generated_title":"Fix the tests","current_model_id":"grok-4.6"}`
	if err := os.WriteFile(filepath.Join(dir, "summary.json"), []byte(summary), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, updatesFile)
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// update is one updates.jsonl line.
func update(us int64, method, u string) string {
	return `{"timestamp":` + itoa(us/1e6) + `,"timestamp_us":` + itoa(us) + `,"method":"` + method + `","params":{"sessionId":"s1","update":` + u + `}}`
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

// A terminal's session is listed with its folder and title, and reads as
// one turn: the prompt, the text joined from its chunks, one row per tool
// call with its fullest input, and its result.
func TestTerminalSessionsAreListedAndRead(t *testing.T) {
	p := New(agent.Dependencies{Root: t.TempDir()})
	defer p.Close()
	cwd := t.TempDir()
	path := writeSession(t, p.home, cwd, "s1",
		update(1765700000000000, "session/update", `{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"Run the tests"}}`),
		update(1765700001000000, "session/update", `{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"Let me "}}`),
		update(1765700001100000, "session/update", `{"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"check."}}`),
		update(1765700002000000, "session/update", `{"sessionUpdate":"tool_call","toolCallId":"t1","title":"bash","kind":"other","status":"pending","rawInput":{"command":"go test"}}`),
		update(1765700002100000, "session/update", `{"sessionUpdate":"tool_call_update","toolCallId":"t1","title":"Execute go test","kind":"execute","status":"in_progress","rawInput":{"variant":"Bash","command":"go test","description":"Run tests"},"_meta":{"x.ai/tool":{"name":"bash","kind":"execute"}}}`),
		update(1765700003000000, "session/update", `{"sessionUpdate":"tool_call_update","toolCallId":"t1","status":"completed","content":[{"type":"content","content":{"type":"text","text":"ok"}}]}`),
		update(1765700004000000, "session/update", `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"All "}}`),
		update(1765700004100000, "session/update", `{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"pass."}}`),
		update(1765700004200000, "_x.ai/session/update", `{"sessionUpdate":"response_completed","usage":{"input_tokens":10}}`),
	)
	metas, err := p.Sessions().List()
	if err != nil || len(metas) != 1 {
		t.Fatalf("list %+v %v", metas, err)
	}
	m := metas[0]
	if m.ID != "s1" || m.Cwd != cwd || m.Title != "Fix the tests" || m.Model != "grok-4.6" || m.Path != path {
		t.Fatalf("meta %+v", m)
	}
	if cwd, ok := p.adoptable("s1"); !ok || cwd != m.Cwd {
		t.Fatalf("adoptable %q %v", cwd, ok)
	}
	events, err := session.ReadAll(m, p.Sessions())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range events {
		row := string(e.Kind)
		switch {
		case e.Tool != nil && e.Kind == agent.EventToolCall:
			row += ":" + e.Tool.Name + " " + string(e.Tool.Input)
		case e.Tool != nil:
			row += ":" + e.Tool.Output
		default:
			row += ":" + e.Text
		}
		if e.TurnID == "" {
			row += " (no turn)"
		}
		got = append(got, row)
	}
	want := []string{
		"user_message:Run the tests", "reasoning:Let me check.",
		`tool_call:bash {"variant":"Bash","command":"go test","description":"Run tests"}`,
		"tool_result:ok", "text:All pass.",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("events\n%s", strings.Join(got, "\n"))
	}
}

// A session grok opened for the catalog, or never prompted, isn't a chat.
func TestUnpromptedSessionsAreLeftOut(t *testing.T) {
	p := New(agent.Dependencies{Root: t.TempDir()})
	defer p.Close()
	empty := writeSession(t, p.home, t.TempDir(), "s2")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	catalog, _ := p.catalogDir()
	writeSession(t, p.home, catalog, "s3", update(1, "session/update", `{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"x"}}`))
	if metas, _ := p.Sessions().List(); len(metas) != 0 {
		t.Fatalf("listed %+v", metas)
	}
}

func TestModelCallsAreBilledFromTheLog(t *testing.T) {
	p := New(agent.Dependencies{Root: t.TempDir()})
	defer p.Close()
	cwd := t.TempDir()
	path := writeSession(t, p.home, cwd, "s1")
	parse := p.NewFileUsageParser(path)
	got := parse([]byte(update(1765700004200000, "_x.ai/session/update",
		`{"sessionUpdate":"response_completed","message_id":"m1","usage":{"input_tokens":120,"output_tokens":30,"cache_read_input_tokens":900,"cache_creation_input_tokens":5,"reasoning_tokens":12}}`)))
	want := shipping.Record{Key: "grok:m1", Session: "s1", Cwd: cwd, TimestampMs: 1765700004200, Model: "grok-4.6",
		Tokens: shipping.Tokens{Uncached: 120, Cached: 900, Creation: 5, Output: 30, Reasoning: 12}}
	if got == nil || *got != want {
		t.Fatalf("got %+v", got)
	}
	// A model switch the log records bills the calls after it to that model.
	if parse([]byte(update(1765700005000000, "session/update",
		`{"sessionUpdate":"config_option_update","configOptions":[{"id":"model","category":"model","currentValue":"grok-4.5"}]}`))) != nil {
		t.Error("a model switch billed")
	}
	if r := parse([]byte(update(1765700006000000, "_x.ai/session/update", `{"sessionUpdate":"response_completed","usage":{"input_tokens":1}}`))); r == nil || r.Model != "grok-4.5" || r.Key != "" {
		t.Errorf("after the switch %+v", r)
	}
	if p.NewFileUsageParser(filepath.Join(filepath.Dir(path), "chat_history.jsonl"))([]byte(`{"type":"response_completed"}`)) != nil {
		t.Error("chat_history.jsonl billed")
	}
	if roots := p.UsageRoots(); len(roots) != 1 || filepath.Dir(roots[0]) != p.Definition().Tool.Home {
		t.Errorf("roots %v", roots)
	}
}

func TestBillingBecomesTheCreditWindow(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	raw := `{"config":{"creditUsagePercent":37.25,"currentPeriod":{"type":"USAGE_PERIOD_TYPE_WEEKLY","start":"2026-12-10T00:00:00Z","end":"2026-12-17T00:00:00Z"},"prepaidBalance":{"val":1250}},"subscription_tier":"SuperGrok Heavy"}`
	u, err := billingUsage([]byte(raw), now)
	if err != nil || !u.Available || u.Plan != "SuperGrok Heavy" || len(u.Windows) != 1 {
		t.Fatalf("%+v %v", u, err)
	}
	w := u.Windows[0]
	if w.UsedPercent != 37.3 || w.WindowMinutes != 10080 || w.Label != "Weekly" || w.ResetsAt != time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC).Unix() || !w.IsActive {
		t.Fatalf("window %+v", w)
	}
	if u.Balance == nil || u.Balance.Remaining != 12.5 || u.Balance.Unit != "usd" {
		t.Fatalf("balance %+v", u.Balance)
	}
	// An older server's budget and what was spent of it.
	legacy := `{"config":{"monthlyLimit":{"val":10000},"used":{"val":2500},"billingPeriodStart":"2026-12-01T00:00:00Z","billingPeriodEnd":"2027-01-01T00:00:00Z"}}`
	if u, err := billingUsage([]byte(legacy), now); err != nil || u.Windows[0].UsedPercent != 25 || u.Windows[0].Label != "31d" {
		t.Fatalf("legacy %+v %v", u, err)
	}
	if _, err := billingUsage([]byte(`{"config":null}`), now); err == nil {
		t.Error("no config read as usage")
	}
}

func TestSignInIsReadFromGroksCredentials(t *testing.T) {
	t.Setenv("XAI_API_KEY", "")
	t.Setenv("GROK_CODE_XAI_API_KEY", "")
	home := t.TempDir()
	if ok, _, _ := signedIn(home); ok {
		t.Fatal("no file read as signed in")
	}
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, _, _ := signedIn(home); ok {
		t.Fatal("an empty file read as signed in")
	}
	creds := `{"https://auth.x.ai::client":{"key":"k","refresh_token":"r","email":"dev@example.com"}}`
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(creds), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, _, account := signedIn(home); !ok || account == nil || account.Email != "dev@example.com" {
		t.Fatalf("signed in %v %+v", ok, account)
	}
	t.Setenv("XAI_API_KEY", "xai-test")
	if ok, source, _ := signedIn(t.TempDir()); !ok || source != "env:XAI_API_KEY" {
		t.Fatalf("api key %v %q", ok, source)
	}
}
