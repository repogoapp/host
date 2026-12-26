package antigravity

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agents/acp"
)

// writeLog writes an agy conversation's log of steps under p's folder.
func writeLog(t *testing.T, p *Provider, session string, steps ...map[string]any) {
	t.Helper()
	path := logPath(p.home, session)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for i, s := range steps {
		s["step_index"] = i
		line, _ := json.Marshal(s)
		b.Write(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func calls(names ...string) map[string]any {
	var list []any
	for i := 0; i < len(names); i += 2 {
		list = append(list, map[string]any{"name": names[i], "args": json.RawMessage(names[i+1])})
	}
	return map[string]any{"type": "PLANNER_RESPONSE", "tool_calls": list}
}

func result(content string) map[string]any {
	return map[string]any{"type": "GENERIC", "status": "DONE",
		"content": "Created At: 2026-12-11T01:30:26-05:00\nCompleted At: 2026-12-11T01:30:30-05:00\n" + content}
}

// ACP sends no result for agy's web searches and tasks; the log has them,
// found by the tool and its input whatever order its keys are in.
func TestOutputReadsWhatACPLeftOutFromTheLog(t *testing.T) {
	p := New(agent.Dependencies{Root: t.TempDir()})
	writeLog(t, p, "s1",
		calls("search_web", `{"query":"mac mini","domain":"apple.com"}`, "manage_task", `{"Action":"status"}`),
		result("The search returned the following summary:\nRent for a day."),
	)
	got, ok := p.output("s1", "search_web", json.RawMessage(`{"domain":"apple.com","query":"mac mini"}`), "")
	if !ok || got != "The search returned the following summary:\nRent for a day." {
		t.Fatalf("search: %q %v", got, ok)
	}
	// Not in the log yet: asked again.
	if got, ok := p.output("s1", "Run manage_task", json.RawMessage(`{"Action":"status"}`), ""); ok {
		t.Fatalf("task answered early: %q", got)
	}
	// What ACP did send is kept, without agy's timing lines.
	got, ok = p.output("s1", "run_command", nil, "Created At: x\nCompleted At: y\nCommand exited with code 0.")
	if !ok || got != "Command exited with code 0." {
		t.Fatalf("command: %q %v", got, ok)
	}
}

// A long result agy saved to a file is read from it, and only from agy's own
// folders.
func TestLongResultsAreReadFromTheFileAgySavedThemTo(t *testing.T) {
	p := New(agent.Dependencies{Root: t.TempDir()})
	saved := filepath.Join(p.home, "brain", "s1", ".system_generated", "steps", "5", "output.txt")
	if err := os.MkdirAll(filepath.Dir(saved), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(saved, []byte("Created At: x\nCompleted At: y\nthe whole list"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, sent := range []string{
		"The tool's output was truncated due to being too long. You can find the full output in a file at file://" + saved + ".\n\nHere is a preview…",
		"The output was large and was saved to: file://" + saved,
		"file://" + saved,
	} {
		if got := p.resultText(sent); got != "the whole list" {
			t.Fatalf("%q read %q", sent, got)
		}
	}
	outside := "file:///etc/.system_generated/steps/1/output.txt"
	if got := p.resultText(outside); got != outside {
		t.Fatalf("read outside agy's folders: %q", got)
	}
}

// A chat RepoGo ran, read back, takes the results it saved empty from the
// log: the n-th search for a query gets the log's n-th.
func TestSavedEmptyResultsAreFilledWhenRead(t *testing.T) {
	p := New(agent.Dependencies{Root: t.TempDir()})
	writeLog(t, p, "s1",
		calls("search_web", `{"query":"a"}`, "read_file", `{"Path":"/x"}`),
		result("first a"), result("file x"),
		calls("search_web", `{"query":"a"}`),
		result("second a"),
	)
	m := &matcher{fill: &filler{p: p, links: func() map[string]acp.Link { return map[string]acp.Link{"s1": {Chat: "chat1"}} }}}
	ev := func(kind agent.EventKind, id, name, input, output string) agent.Event {
		tool := &agent.ToolCall{CallID: id, Name: name, Output: output}
		if input != "" {
			tool.Input = json.RawMessage(input)
		}
		return agent.Event{Kind: kind, SessionID: "chat1", TurnID: "t", Tool: tool}
	}
	out := m.apply([]agent.Event{
		ev(agent.EventToolCall, "c1", "search_web", `{"query":"a"}`, ""),
		ev(agent.EventToolCall, "c2", "read_file", `{"Path":"/x"}`, ""),
		ev(agent.EventToolResult, "c1", "search_web", "", ""),
		ev(agent.EventToolResult, "c2", "read_file", "", "kept"),
		ev(agent.EventToolCall, "c3", "search_web", `{"query":"a"}`, ""),
		ev(agent.EventToolResult, "c3", "search_web", "", ""),
	})
	var got []string
	for _, e := range out {
		if e.Kind == agent.EventToolResult {
			got = append(got, e.Tool.Output)
		}
	}
	if strings.Join(got, "|") != "first a|kept|second a" {
		t.Fatalf("results %q", got)
	}
}

// agy answers a subagent's call with where it runs, so its page reads the
// report from the subagent's own log.
func TestASubagentsPageShowsItsReport(t *testing.T) {
	said := func(text string) map[string]any {
		return map[string]any{"type": "PLANNER_RESPONSE", "content": text}
	}
	for name, c := range map[string]struct {
		log  []map[string]any
		want string
	}{
		"said":    {[]map[string]any{said("Looking."), said("Two bugs.")}, "Two bugs."},
		"sent":    {[]map[string]any{calls("send_message", `{"Message":"Two bugs.","Recipient":"r"}`), said("Sent.")}, "Two bugs."},
		"working": {[]map[string]any{calls("read_file", `{"Path":"a.go"}`)}, "Async agent launched."},
		"gone":    {nil, ""},
	} {
		p := New(agent.Dependencies{Root: t.TempDir()})
		if c.log != nil {
			writeLog(t, p, "c1", c.log...)
		}
		got := p.Resolve(agent.ToolCall{
			Name: "invoke_subagent", Input: json.RawMessage(`{"Role":"Reviewer","Prompt":"Review"}`),
			Output: "Created the following subagent:\n{\n  \"conversationId\":  \"c1\",\n  \"logAbsoluteUri\":  \"file:///x\"\n}\nThe subagent will send you a message.",
		})
		if got.Output != c.want {
			t.Errorf("%s: %q, want %q", name, got.Output, c.want)
		}
		if c.log == nil {
			continue
		}
		log := logPath(p.home, "c1")
		pieces := filepath.Join(filepath.Dir(log), "chunks", "transcript_full")
		if err := os.MkdirAll(pieces, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(log, filepath.Join(pieces, "00000000.jsonl")); err != nil {
			t.Fatal(err)
		}
		if got := p.report("c1"); got != c.want {
			t.Errorf("%s in pieces: %q, want %q", name, got, c.want)
		}
	}
}
