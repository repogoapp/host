package antigravity

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agents/acp"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/toollabel"
)

// agy's ACP results leave out what several of its tools answered (a web
// search's summary, a task's status and log, a subagent's id, a question's
// answer, its own MCP calls), point at a file for a long one, and put timing
// lines first. Its log has them all, so a result is completed from there: the
// call is found by its tool's name and input, as the log has no call ids.

// output is acp.Config's Output for agy: the text ACP sent, tidied, when it
// has the result; else the log's result for the newest call of this tool with
// this input, false while the log hasn't it yet.
func (p *Provider) output(session, tool string, input json.RawMessage, sent string) (string, bool) {
	if text := p.resultText(sent); text != "" {
		return text, true
	}
	calls := p.logs.calls(p.sessionLog(session))
	key := callKey(tool, input)
	for i := len(calls) - 1; i >= 0; i-- {
		if calls[i].key == key {
			if !calls[i].answered {
				return "", false
			}
			return p.resultText(calls[i].result), true
		}
	}
	return "", false
}

// sessionLog is the log of an agy conversation: agy's own, or the desktop
// app's for one it ran.
func (p *Provider) sessionLog(session string) string {
	if session == "" || strings.ContainsAny(session, `/\`) {
		return ""
	}
	path := logPath(p.home, session)
	if _, err := os.Stat(path); err != nil {
		if app := logPath(p.appHome, session); fileExists(app) {
			return app
		}
	}
	return path
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// logCall is one tool call in agy's log and the result its log gave it.
type logCall struct {
	key      string
	result   string
	answered bool
}

// callKey names a call by its tool and its input, whose keys are put in order
// so ACP's input and the log's arguments compare equal.
func callKey(tool string, input json.RawMessage) string {
	tool = strings.TrimPrefix(tool, "Run ")
	var v any
	if len(input) == 0 || json.Unmarshal(input, &v) != nil || v == nil {
		return tool + " {}"
	}
	canonical, _ := json.Marshal(v)
	return tool + " " + string(canonical)
}

// logCalls reads agy's logs into their calls, keeping the last read of each
// until the file changes: a turn asks once per finished call.
type logCalls struct {
	mu    sync.Mutex
	path  string
	size  int64
	mtime time.Time
	read  []logCall
}

func (l *logCalls) calls(path string) []logCall {
	info, err := os.Stat(path)
	if path == "" || err != nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if path == l.path && info.Size() == l.size && info.ModTime().Equal(l.mtime) {
		return l.read
	}
	read, err := readLogCalls(path)
	if err != nil {
		return nil
	}
	l.path, l.size, l.mtime, l.read = path, info.Size(), info.ModTime(), read
	return read
}

// readLogCalls is a log's calls in order, each with the result step that
// answered it: agy runs a step's calls in order, so a result answers the
// oldest call still waiting. A step logged twice (running, then done) keeps
// its last reading.
func readLogCalls(path string) ([]logCall, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	type step struct {
		Index     int64  `json:"step_index"`
		Type      string `json:"type"`
		Content   string `json:"content"`
		Error     string `json:"error"`
		ToolCalls []struct {
			Name string          `json:"name"`
			Args json.RawMessage `json:"args"`
		} `json:"tool_calls"`
	}
	steps := map[int64]step{}
	r := bufio.NewReader(f)
	for {
		line, err := r.ReadBytes('\n')
		var s step
		if json.Unmarshal(line, &s) == nil && (s.Type == "PLANNER_RESPONSE" || s.Type == "GENERIC") {
			steps[s.Index] = s
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
	}
	order := make([]int64, 0, len(steps))
	for i := range steps {
		order = append(order, i)
	}
	slices.Sort(order)
	var calls []logCall
	waiting := 0
	for _, i := range order {
		s := steps[i]
		if s.Type == "PLANNER_RESPONSE" {
			for _, c := range s.ToolCalls {
				calls = append(calls, logCall{key: callKey(c.Name, c.Args)})
			}
			continue
		}
		if waiting < len(calls) {
			calls[waiting].result = toolText(s.Content)
			if calls[waiting].result == "" {
				calls[waiting].result = s.Error
			}
			calls[waiting].answered = true
			waiting++
		}
	}
	return calls, nil
}

// savedOutput is agy's note that a long result is in a file of its own,
// as the log and ACP write it.
var savedOutput = regexp.MustCompile(`^(?:The tool's output was truncated due to being too long\. You can find the full output in a file at |The output was large and was saved to: )?file://(\S+?/\.system_generated/steps/\d+/output\.txt)\.?(?:\s|$)`)

// resultText is a result as the phone shows it: without agy's timing lines
// and error preamble, and a long one read from the file agy saved it to.
func (p *Provider) resultText(text string) string {
	text = strings.TrimPrefix(toolText(text), "Encountered error in step execution: ")
	m := savedOutput.FindStringSubmatch(text)
	if m == nil || !p.ownsFile(m[1]) {
		return text
	}
	f, err := os.Open(m[1])
	if err != nil {
		return text
	}
	defer f.Close()
	full, err := io.ReadAll(io.LimitReader(f, outputLimit))
	if err != nil || len(full) == 0 {
		return text
	}
	return toolText(string(full))
}

// startedSubagent is agy's answer to starting a subagent, naming the
// conversation it runs in.
var startedSubagent = regexp.MustCompile(`^Created the following subagent:\s*\{\s*"conversationId":\s*"([^"]+)"`)

// report is the last message a subagent sent, or else the last thing it said,
// which is what agy passes on to the agent that started it. Before it says
// anything, it is the line the apps read as a subagent still working; with
// its log gone, nothing.
func (p *Provider) report(id string) string {
	log := p.sessionLog(id)
	if !fileExists(log) {
		// agy keeps some logs only in numbered pieces; the last has the end.
		pieces, _ := filepath.Glob(filepath.Join(filepath.Dir(log), "chunks", "transcript_full", "*.jsonl"))
		if len(pieces) == 0 {
			return ""
		}
		log = pieces[len(pieces)-1]
	}
	events, err := session.ReadAll(session.Meta{ID: id, Path: log}, p.Sessions())
	if err != nil {
		return ""
	}
	said, sent := "", ""
	for _, e := range events {
		switch {
		case e.Kind == agent.EventText:
			said = e.Text
		case e.Kind == agent.EventToolCall && e.Tool.Name == "send_message":
			args, _ := toollabel.Input(e.Tool.Input)
			sent = toollabel.String(args, "Message")
		}
	}
	if sent != "" {
		return sent
	}
	if said != "" {
		return said
	}
	return "Async agent launched."
}

// outputLimit is as much of a saved result as is read; the transcript keeps
// less.
const outputLimit = 64 << 10

// ownsFile reports a path inside agy's or the desktop app's conversations.
func (p *Provider) ownsFile(path string) bool {
	path = filepath.Clean(path)
	for _, home := range []string{p.home, p.appHome} {
		if rel, err := filepath.Rel(filepath.Join(home, "brain"), path); err == nil && !strings.HasPrefix(rel, "..") {
			return true
		}
	}
	return false
}

// filler completes the results of a chat RepoGo ran as it is read back, for
// ones saved before the turn completed them: the n-th result of a tool with
// an input is the log's n-th call of that tool with that input.
type filler struct {
	p     *Provider
	links func() map[string]acp.Link
	// calls is the log's, read the first time a result needs it.
	calls  []logCall
	loaded bool
	// keys is each call's key by its id; seen counts the results read so far
	// by key.
	keys map[string]string
	seen map[string]int
}

func (f *filler) call(e agent.Event) {
	if f.keys == nil {
		f.keys, f.seen = map[string]string{}, map[string]int{}
	}
	f.keys[e.Tool.CallID] = callKey(e.Tool.Name, e.Tool.Input)
}

func (f *filler) result(e agent.Event) agent.Event {
	key, ok := f.keys[e.Tool.CallID]
	if !ok {
		return e
	}
	n := f.seen[key]
	f.seen[key]++
	result := *e.Tool
	result.Output = f.p.resultText(result.Output)
	if result.Output == "" {
		for _, c := range f.logCalls(e.SessionID) {
			if c.key != key {
				continue
			}
			if n == 0 {
				result.Output = f.p.resultText(c.result)
				break
			}
			n--
		}
	}
	e.Tool = &result
	return e
}

// logCalls is the log of the agy conversation a chat of RepoGo's runs.
func (f *filler) logCalls(chat string) []logCall {
	if !f.loaded {
		f.loaded = true
		for session, l := range f.links() {
			if l.Chat == chat {
				f.calls = f.p.logs.calls(f.p.sessionLog(session))
				break
			}
		}
	}
	return f.calls
}
