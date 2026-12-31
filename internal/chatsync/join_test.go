package chatsync

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agents/claude"
	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
)

// otherAgent is a second provider whose file holds one prompt per line.
type otherAgent struct{ file string }

func (otherAgent) Kind() agent.Kind { return agent.KindCodex }
func (p otherAgent) List() ([]session.Meta, error) {
	info, err := os.Stat(p.file)
	if err != nil {
		return nil, nil
	}
	return []session.Meta{{Agent: agent.KindCodex, ID: "other", Cwd: "/srv/demo", Path: p.file, UpdatedAt: info.ModTime(), SizeBytes: info.Size()}}, nil
}
func (otherAgent) ParseLine(line []byte) ([]agent.Event, string) {
	return []agent.Event{{Kind: agent.EventUserMessage, Text: strings.TrimSpace(string(line))}}, ""
}

// lateReport is a switched chat whose Claude session launched a background
// agent before the cut, so its report can arrive after it.
type lateReport struct {
	t             *testing.T
	dir           string
	claude, other string
	sessions      *session.Store
	db            *store.Store
	sync          *Syncer
	id            store.ChatID
}

const lateChat store.ChatID = "claude:late"

func openLateReport(t *testing.T) *lateReport {
	t.Helper()
	h := startLateReport(t)
	h.append(h.other, "asked the other agent")
	h.move(agent.KindClaude, "codex:other", false)
	return h
}

// startLateReport is the chat before it switches.
func startLateReport(t *testing.T) *lateReport {
	t.Helper()
	home := t.TempDir()
	h := &lateReport{t: t, dir: t.TempDir(), other: filepath.Join(home, "other")}
	project := filepath.Join(home, ".claude", "projects", "-srv-demo")
	if err := os.MkdirAll(project, 0o755); err != nil {
		t.Fatal(err)
	}
	h.claude = filepath.Join(project, "late.jsonl")
	h.append(h.claude, claudeLine("late", "audit this"),
		h.record("assistant", []map[string]any{{"type": "tool_use", "id": "toolu_task", "name": "Agent", "input": map[string]any{"description": "Audit"}}}),
		h.record("user", []map[string]any{{"type": "tool_result", "tool_use_id": "toolu_task", "content": "launched"}}),
		h.record("assistant", []map[string]any{{"type": "text", "text": "it is running"}}))
	h.sessions = session.NewStore(claude.NewSessions(filepath.Join(home, ".claude")), otherAgent{h.other})
	h.open()
	h.sweep()
	var err error
	if h.id, err = h.db.ResolveChatID(lateChat); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *lateReport) open() {
	h.t.Helper()
	db, err := store.Open(h.dir)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { db.Close() })
	h.db, h.sync = db, New(h.sessions, db, slog.New(slog.DiscardHandler))
}

func (h *lateReport) record(role string, content any) string {
	b, err := json.Marshal(map[string]any{"type": role, "cwd": "/srv/demo", "sessionId": "late",
		"message": map[string]any{"role": role, "content": content}})
	if err != nil {
		h.t.Fatal(err)
	}
	return string(b)
}

func (h *lateReport) append(path string, lines ...string) {
	h.t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		h.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(strings.Join(lines, "\n") + "\n"); err != nil {
		h.t.Fatal(err)
	}
}

func (h *lateReport) report() {
	h.append(h.claude, h.record("user", "<task-notification>\n<tool-use-id>toolu_task</tool-use-id>\n"+
		"<status>completed</status>\n<result>found two bugs</result>\n</task-notification>"))
}

// sweep fails the test when any chat could not be brought up to date.
func (h *lateReport) sweep() {
	h.t.Helper()
	if stats := h.sync.once(h.t.Context(), 64); stats.errors > 0 {
		h.t.Errorf("the sweep left %d chats behind", stats.errors)
	}
}

func (h *lateReport) move(from agent.Kind, to store.ChatID, resume bool) {
	h.t.Helper()
	if err := h.tryMove(from, to, resume); err != nil {
		h.t.Fatalf("switch to %s: %v", to, err)
	}
}

func (h *lateReport) tryMove(from agent.Kind, to store.ChatID, resume bool) error {
	h.t.Helper()
	ranges, err := h.db.ChatSessions(h.id)
	if err != nil {
		h.t.Fatal(err)
	}
	src, err := h.sync.SwitchSources(h.t.Context(), append(slices.Clone(ranges), store.ChatSession{Session: to}), "/srv/demo")
	if err != nil {
		h.t.Fatal(err)
	}
	var attempt *store.SwitchAttempt
	if resume {
		key := store.SwitchKey{Scope: "phone", Key: strconv.Itoa(len(ranges)), Hash: []byte("hash")}
		attempt = &store.SwitchAttempt{Key: key, TurnID: key.Key, Resume: true}
	}
	at := chatswitch.Head{Agent: from, Position: len(ranges) - 1}
	return h.db.CommitSwitch(h.id, at, to, time.Now(), src, attempt)
}

// check reads the chat's prompts and how its background call reads.
func (h *lateReport) check(call string, prompts ...string) store.Page {
	h.t.Helper()
	page, err := h.db.Messages(lateChat, 0, 100)
	if err != nil {
		h.t.Fatal(err)
	}
	var got, calls []string
	for _, e := range page.Events {
		switch e.Kind {
		case string(agent.EventUserMessage):
			got = append(got, e.Text)
		case string(agent.EventToolResult):
			var tool agent.ToolCall
			if err := json.Unmarshal([]byte(e.Tool), &tool); err != nil {
				h.t.Fatal(err)
			}
			calls = append(calls, tool.Output)
		}
	}
	if !slices.Equal(got, prompts) || !slices.Equal(calls, []string{call}) {
		h.t.Errorf("prompts %q, results %q; want %q, %q", got, calls, prompts, call)
	}
	return page
}

// A report on work begun before the cut rewrites a row the closed range
// covers. The chat keeps that range as it was and goes on.
func TestLateReportInAClosedSession(t *testing.T) {
	h := openLateReport(t)
	before := h.check("launched", "audit this", "asked the other agent")

	h.report()
	h.append(h.claude, claudeLine("late", "asked outside the chat"))
	h.append(h.other, "asked it again")
	h.sweep()
	after := h.check("launched", "audit this", "asked the other agent", "asked it again")
	if after.Generation != before.Generation {
		t.Errorf("generation %d → %d: every app reloads the chat", before.Generation, after.Generation)
	}

	// The cut comes from state.db alone once the cache is gone.
	h.db.Close()
	files, _ := filepath.Glob(filepath.Join(h.dir, "cache.db*"))
	if len(files) == 0 {
		t.Fatal("no cache to rebuild")
	}
	for _, f := range files {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}
	h.open()
	h.sweep()
	h.check("launched", "audit this", "asked the other agent", "asked it again")

	h.append(filepath.Join(filepath.Dir(h.claude), "fresh.jsonl"), strings.ReplaceAll(claudeLine("fresh", "back to Claude"), "late", "fresh"))
	h.move(agent.KindCodex, "claude:fresh", false)
	h.check("launched", "audit this", "asked the other agent", "asked it again", "back to Claude")
}

// The report can also arrive once the chat is back on that session, whose
// earlier range the current one starts after.
func TestLateReportAfterReturning(t *testing.T) {
	h := openLateReport(t)
	h.move(agent.KindCodex, lateChat, true)
	before := h.check("launched", "audit this", "asked the other agent")

	h.report()
	h.append(h.claude, claudeLine("late", "back to Claude"))
	h.sweep()
	after := h.check("launched", "audit this", "asked the other agent", "back to Claude")
	if after.Generation != before.Generation {
		t.Errorf("generation %d → %d: every app reloads the chat", before.Generation, after.Generation)
	}

	// Switching away again closes the visit whose file now holds the report.
	h.move(agent.KindClaude, "codex:other", true)
	h.append(h.claude, claudeLine("late", "asked outside the chat"))
	h.append(h.other, "asked it again")
	h.sweep()
	h.check("launched", "audit this", "asked the other agent", "back to Claude", "asked it again")
}

// The file is the transcript: a closed session edited in place is shown as it
// reads now, without what was added to it since, and the chat goes on.
func TestRewrittenClosedSessionIsFollowed(t *testing.T) {
	h := openLateReport(t)
	data, err := os.ReadFile(h.claude)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.claude, []byte(strings.Replace(string(data), "audit this", "audit that", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	h.append(h.claude, claudeLine("late", "asked outside the chat"))
	h.append(h.other, "asked it again")
	h.sweep()
	h.check("launched", "audit that", "asked the other agent", "asked it again")
}

// Claude's sidecar never says a subagent ended, so its record must not hold
// the chat on one agent for good. The turn that started it does the waiting.
func TestSwitchAfterASubagent(t *testing.T) {
	h := startLateReport(t)
	dir := filepath.Join(strings.TrimSuffix(h.claude, ".jsonl"), "subagents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	h.append(filepath.Join(dir, "agent-a1.meta.json"), `{"agentType":"Explore","toolUseId":"toolu_task"}`)
	h.append(filepath.Join(dir, "agent-a1.jsonl"), claudeLine("late", "the subagent's prompt"))
	// A workflow cut short by a crash: its agent started and never reported.
	run := filepath.Join(dir, "workflows", "run")
	if err := os.MkdirAll(run, 0o755); err != nil {
		t.Fatal(err)
	}
	h.append(filepath.Join(run, "journal.jsonl"), `{"type":"started","agentId":"w1"}`)
	h.sweep()
	if sub, _, err := h.db.SubagentMessages(lateChat, "toolu_task", ""); err != nil || sub.Done {
		t.Fatalf("subagent %+v: %v", sub, err)
	}
	h.append(h.other, "asked the other agent")

	at := time.Now()
	if err := h.db.SetStatus(lateChat, "/srv/demo", agent.ChatWorking, at, store.TurnObservation{}); err != nil {
		t.Fatal(err)
	}
	if err := h.tryMove(agent.KindClaude, "codex:other", false); !errors.Is(err, chatswitch.ErrBusy) {
		t.Fatalf("switch while the turn runs: %v", err)
	}
	if err := h.db.SetStatus(lateChat, "/srv/demo", agent.ChatCompleted, at.Add(time.Second), store.TurnObservation{}); err != nil {
		t.Fatal(err)
	}
	h.move(agent.KindClaude, "codex:other", false)
	h.check("launched", "audit this", "asked the other agent")
}

// growing writes to its file straight after it is listed, as an agent still
// finishing its last lines does.
type growing struct {
	otherAgent
	line *string
}

func (g growing) List() ([]session.Meta, error) {
	metas, err := g.otherAgent.List()
	if *g.line != "" {
		f, openErr := os.OpenFile(g.file, os.O_APPEND|os.O_WRONLY, 0o600)
		if openErr != nil {
			return nil, openErr
		}
		defer f.Close()
		_, err = f.WriteString(*g.line + "\n")
	}
	return metas, err
}

// The cut saves a size and the events before it, so both must be one read.
func TestSwitchSourcesReadOnlyTheSizeTheySave(t *testing.T) {
	file, line := filepath.Join(t.TempDir(), "other"), ""
	if err := os.WriteFile(file, []byte("counted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(session.NewStore(growing{otherAgent{file}, &line}), db, slog.New(slog.DiscardHandler))
	line = "written meanwhile"
	src, err := s.SwitchSources(t.Context(), []store.ChatSession{{Session: "codex:other"}}, "/srv/demo")
	if err != nil {
		t.Fatal(err)
	}
	e := src["codex:other"]
	if len(e.Events) != 1 || e.Events[0].Text != "counted" || e.Meta.SizeBytes != int64(len("counted\n")) {
		t.Fatalf("read %+v for %d bytes", e.Events, e.Meta.SizeBytes)
	}
}

// twoFiles is one session over two files, the first of which grows after the
// first listing.
type twoFiles struct {
	otherAgent
	grow *bool
}

func (p twoFiles) List() ([]session.Meta, error) {
	m := session.Meta{Agent: agent.KindCodex, ID: "other", Cwd: "/srv/demo", Path: p.file + "2", Paths: []string{p.file, p.file + "2"}}
	for _, path := range m.Paths {
		info, err := os.Stat(path)
		if err != nil {
			return nil, err
		}
		m.SizeBytes += info.Size()
		m.UpdatedAt = info.ModTime()
	}
	if *p.grow {
		*p.grow = false
		f, err := os.OpenFile(p.file, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		if _, err := f.WriteString("grown\n"); err != nil {
			return nil, err
		}
	}
	return []session.Meta{m}, nil
}

func TestSwitchSourcesRefuseAnEarlierFileThatGrew(t *testing.T) {
	file, grow := filepath.Join(t.TempDir(), "other"), false
	for path, line := range map[string]string{file: "first\n", file + "2": "second\n"} {
		if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(session.NewStore(twoFiles{otherAgent{file}, &grow}), db, slog.New(slog.DiscardHandler))
	read := func() ([]agent.Event, error) {
		src, err := s.SwitchSources(t.Context(), []store.ChatSession{{Session: "codex:other"}}, "/srv/demo")
		return src["codex:other"].Events, err
	}
	if events, err := read(); err != nil || len(events) != 2 {
		t.Fatalf("both files: %+v %v", events, err)
	}
	grow = true
	if events, err := read(); !errors.Is(err, store.ErrBoundary) {
		t.Fatalf("grown first file: %+v %v", events, err)
	}
	if events, err := read(); err != nil || len(events) != 3 {
		t.Fatalf("settled files: %+v %v", events, err)
	}
}
