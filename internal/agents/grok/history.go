package grok

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agents/acp"
	"github.com/repogoapp/host/internal/session"
)

// history is Grok's chats: the host's files for RepoGo's, and grok's own
// sessions (sessions/<cwd>/<id>/updates.jsonl) for the ones it ran in a
// terminal. A chat RepoGo started names its grok session, which is left
// out; one RepoGo adopted (a terminal chat continued from the phone) has
// grok's id as its own and is read from grok's file, which has every turn.
type history struct {
	host *acp.Sessions
	p    *Provider
}

func (h *history) Kind() agent.Kind { return agent.KindGrok }

func (h *history) List() ([]session.Meta, error) {
	own, err := h.host.List()
	if err != nil {
		return nil, err
	}
	links := h.host.Links()
	out := make([]session.Meta, 0, len(own))
	for _, m := range own {
		if l, ok := links[m.ID]; ok && l.Chat == m.ID {
			continue // adopted: listed from grok's file below
		}
		out = append(out, m)
	}
	catalog, _ := h.p.catalogDir()
	for id, s := range h.p.sessionsByID() {
		if l, ok := links[id]; ok && l.Chat != id {
			continue // RepoGo's own chat, listed from the host's file
		}
		info, err := os.Stat(s.log)
		// A session never prompted (the catalog's) has no updates to show.
		if err != nil || info.Size() == 0 || s.cwd == "" || s.cwd == catalog {
			continue
		}
		// A chat whose folder is gone (a test's) has nowhere to continue.
		if dir, err := os.Stat(s.cwd); err != nil || !dir.IsDir() {
			continue
		}
		title := s.title
		if l, ok := links[id]; ok && l.Title != "" {
			title = l.Title
		}
		out = append(out, session.Meta{
			ID: id, Agent: agent.KindGrok, Cwd: s.cwd, Title: title, Model: s.model,
			Path: s.log, UpdatedAt: info.ModTime(), SizeBytes: info.Size(), Settings: links[id].Settings,
		})
	}
	return out, nil
}

// Rename keeps the user's title in the host's file, adopting a chat that
// has none, so grok's own files are never written to.
func (h *history) Rename(m session.Meta, title string) error {
	if filepath.Base(m.Path) != updatesFile {
		return h.host.Rename(m, title)
	}
	path, err := h.host.Adopt(m.ID, m.Cwd)
	if err != nil {
		return err
	}
	return h.host.Rename(session.Meta{ID: m.ID, Path: path}, title)
}

// Delete takes grok's own log with the host's file, unless a terminal has
// continued it since.
func (h *history) Delete(m session.Meta) error {
	return h.host.DeleteWithLog(m, func(id string) string { return h.p.sessionsByID()[id].log })
}

// ParseLine reads a line of either file: grok's are ACP notifications, with
// a method and params at the top.
func (h *history) ParseLine(line []byte) ([]agent.Event, string) {
	var l logLine
	if json.Unmarshal(line, &l) == nil && l.Method != "" {
		return parseUpdate(l)
	}
	return h.host.ParseLine(line)
}

// Normalize gives grok's rows their turns and joins what it streamed in
// chunks; the host's own rows have both already.
func (h *history) Normalize(events []agent.Event) []agent.Event {
	return (&joiner{}).apply(events)
}

// NewStreamNormalizer does the same for a watched chat as grok writes it.
func (h *history) NewStreamNormalizer() func([]agent.Event) []agent.Event {
	return (&joiner{}).apply
}

// updatesFile is a grok session's log of the ACP updates it sent.
const updatesFile = "updates.jsonl"

// logLine is one line of updates.jsonl: when it was written, and the
// notification.
type logLine struct {
	Timestamp   int64  `json:"timestamp"`
	TimestampUS int64  `json:"timestamp_us"`
	Method      string `json:"method"`
	Params      struct {
		Update struct {
			SessionUpdate string          `json:"sessionUpdate"`
			Content       json.RawMessage `json:"content"`
			ToolCallID    string          `json:"toolCallId"`
			Title         string          `json:"title"`
			Status        string          `json:"status"`
			RawInput      json.RawMessage `json:"rawInput"`
			RawOutput     json.RawMessage `json:"rawOutput"`
			Meta          json.RawMessage `json:"_meta"`
		} `json:"update"`
	} `json:"params"`
}

// logTurn marks a prompt's turn until the joiner gives the rows after it the
// same one.
const logTurn = "grok-"

// parseUpdate is one of grok's updates as events: the user's prompt, the
// agent's text and thinking, and its tool calls and their results.
func parseUpdate(l logLine) ([]agent.Event, string) {
	at := ""
	if l.TimestampUS > 0 {
		at = time.UnixMicro(l.TimestampUS).UTC().Format(time.RFC3339Nano)
	} else if l.Timestamp > 0 {
		at = time.Unix(l.Timestamp, 0).UTC().Format(time.RFC3339Nano)
	}
	u := l.Params.Update
	var out []agent.Event
	switch u.SessionUpdate {
	case "user_message_chunk":
		if text := blockText(u.Content); text != "" {
			turn := logTurn + strconv.FormatInt(max(l.TimestampUS, l.Timestamp), 10)
			out = append(out, agent.Event{Kind: agent.EventUserMessage, TurnID: turn, Text: text})
		}
	case "agent_message_chunk":
		if text := blockText(u.Content); text != "" {
			out = append(out, agent.Event{Kind: agent.EventText, Text: text})
		}
	case "agent_thought_chunk":
		if text := blockText(u.Content); text != "" {
			out = append(out, agent.Event{Kind: agent.EventReasoning, Text: text})
		}
	case "tool_call", "tool_call_update":
		if u.ToolCallID == "" {
			break
		}
		name := toolName(u.Meta, u.RawInput)
		if name == "" {
			name = u.Title
		}
		if present(u.RawInput) || u.SessionUpdate == "tool_call" {
			out = append(out, agent.Event{Kind: agent.EventToolCall, Tool: &agent.ToolCall{CallID: u.ToolCallID, Name: name, Input: u.RawInput}})
		}
		if u.Status == "completed" || u.Status == "failed" {
			out = append(out, agent.Event{Kind: agent.EventToolResult, Tool: &agent.ToolCall{
				CallID: u.ToolCallID, Name: name, Output: toolOutput(u.Content, u.RawOutput), IsError: u.Status == "failed",
			}})
		}
	}
	return out, at
}

// joiner gives grok's rows the turn of the prompt before them, joins text
// and thinking streamed in chunks, keeps one row per tool call with its
// fullest input, and one result per call. A thought with no call beside it
// that the apps show becomes an agent.EventThought, as a live turn keeps it
// (acp.Config.Shows). It keeps its state across reads of a streaming log.
type joiner struct {
	// held is a thought waiting to see which it is, so the log's last one
	// isn't read until something follows it; hasTool is set once a call the
	// apps show has come since the last text.
	held    *agent.Event
	hasTool bool
	turn    string
	calls   map[string]*agent.ToolCall
	done    map[string]bool
}

func (j *joiner) apply(events []agent.Event) []agent.Event {
	if j.calls == nil {
		j.calls, j.done = map[string]*agent.ToolCall{}, map[string]bool{}
	}
	// Not in place: a thought held since the last read adds a row to this one.
	out := make([]agent.Event, 0, len(events)+1)
	for _, e := range events {
		if e.TurnID != "" {
			j.turn = e.TurnID
		} else {
			e.TurnID = j.turn
		}
		if e.Kind == agent.EventReasoning && !j.hasTool {
			if j.held == nil {
				j.held = &e
			} else {
				j.held.Text += e.Text
			}
			continue
		}
		if e.Kind != agent.EventToolCall && e.Kind != agent.EventToolResult && e.Kind != agent.EventReasoning {
			if j.held != nil {
				j.held.Kind = agent.EventThought
				out = append(out, *j.held)
			}
			j.held, j.hasTool = nil, false
		}
		switch {
		case e.Kind == agent.EventToolCall && e.Tool != nil:
			if call := j.calls[e.Tool.CallID]; call != nil {
				// A later reading names the call fully; the row keeps its place.
				if present(e.Tool.Input) {
					call.Input = e.Tool.Input
				}
				if e.Tool.Name != "" {
					call.Name = e.Tool.Name
				}
				continue
			}
			call := *e.Tool
			j.calls[call.CallID] = &call
			e.Tool = &call
			if shows(call) {
				if j.held != nil {
					out = append(out, *j.held)
				}
				j.held, j.hasTool = nil, true
			}
		case e.Kind == agent.EventToolResult && e.Tool != nil:
			if j.done[e.Tool.CallID] {
				continue
			}
			j.done[e.Tool.CallID] = true
		case (e.Kind == agent.EventText || e.Kind == agent.EventReasoning) && len(out) > 0:
			if last := &out[len(out)-1]; last.Kind == e.Kind && last.TurnID == e.TurnID {
				last.Text += e.Text
				continue
			}
		}
		out = append(out, e)
	}
	return out
}

// grokSession is what a session's summary says about it: its folder, title
// and model, and its log.
type grokSession struct {
	cwd, title, model, log string
}

// sessionsByID is grok's sessions by id, from the summary each keeps beside
// its log: sessions/<encoded cwd>/<id>/summary.json.
func (p *Provider) sessionsByID() map[string]grokSession {
	out := map[string]grokSession{}
	paths, _ := filepath.Glob(filepath.Join(p.home, "sessions", "*", "*", "summary.json"))
	for _, path := range paths {
		var s struct {
			Info struct {
				ID  string `json:"id"`
				Cwd string `json:"cwd"`
			} `json:"info"`
			Title          string `json:"title"`
			GeneratedTitle string `json:"generated_title"`
			CurrentModelID string `json:"current_model_id"`
		}
		raw, err := os.ReadFile(path)
		if err != nil || json.Unmarshal(raw, &s) != nil {
			continue
		}
		id := s.Info.ID
		if id == "" {
			id = filepath.Base(filepath.Dir(path))
		}
		out[id] = grokSession{
			cwd: s.Info.Cwd, title: firstOf(s.Title, s.GeneratedTitle), model: s.CurrentModelID,
			log: filepath.Join(filepath.Dir(path), updatesFile),
		}
	}
	return out
}

// blockText is a content block's text.
func blockText(raw json.RawMessage) string {
	var b struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &b) != nil || b.Type != "text" {
		return ""
	}
	return b.Text
}

// toolOutput is a finished call's text, its diffs, or else its raw output.
func toolOutput(content, rawOutput json.RawMessage) string {
	var items []struct {
		Type    string `json:"type"`
		Path    string `json:"path"`
		NewText string `json:"newText"`
		Content struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	_ = json.Unmarshal(content, &items)
	var parts []string
	for _, item := range items {
		switch {
		case item.Type == "content" && item.Content.Type == "text" && item.Content.Text != "":
			parts = append(parts, item.Content.Text)
		case item.Type == "diff":
			parts = append(parts, item.Path+"\n"+item.NewText)
		}
	}
	out := strings.Join(parts, "\n")
	if out == "" && present(rawOutput) {
		var s string
		if json.Unmarshal(rawOutput, &s) == nil {
			out = s
		} else {
			out = mcpText(string(rawOutput))
		}
	}
	if len(out) > outputLimit {
		out = out[:outputLimit]
	}
	return out
}

// outputLimit is as much of a result as a history row keeps.
const outputLimit = 64 << 10

func present(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s != "" && s != "null"
}
