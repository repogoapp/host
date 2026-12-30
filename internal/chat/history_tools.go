package chat

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/chatwire"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/toollabel"
)

// historyTool is a call as the transcript may show it: never its input, its
// output or a title an agent wrote, which can hold secrets.
type historyTool struct {
	callID string // pairs parallel calls within the page
	label  string
	kinds  []toollabel.Kind // one per call, as a Codex code cell can make several
	file   string           // what a read or an edit worked on, when known
	state  string           // empty once the call has succeeded
	exit   *int
}

const (
	toolUnanswered  = "result not on this page"
	toolFailed      = "failed"
	toolInterrupted = "interrupted"
	toolUnreadable  = "too large to read"
)

func readTool(row store.HistoryRow, wire *chatwire.Builder, mask func(string) string) *historyTool {
	out := &historyTool{label: "Tool"}
	if row.Kind == string(agent.EventToolResult) {
		out.label = "Result of an earlier call"
	}
	var recorded store.RecordedTool
	if json.Unmarshal([]byte(row.Tool), &recorded) != nil {
		out.state = toolUnreadable
		return out
	}
	call := recorded.ToolCall
	out.callID = call.CallID
	if call.Name != "" {
		shown := wire.HistoryLabel(row.Agent, call)
		out.label = strings.ToValidUTF8(chatswitch.Masked(safeLabel(shown), mask), "")
		if file := workedOn(shown); file != "" {
			out.file = chatswitch.Masked(file, mask)
		}
		names := shown.Calls
		if len(names) < 2 {
			names = []string{shown.Name}
		}
		for _, name := range names {
			kind := shown.Kind
			if len(names) > 1 {
				kind = wire.HistoryLabel(row.Agent, agent.ToolCall{Name: name}).Kind
			}
			// Checking on a running command isn't another command.
			if name != "write_stdin" {
				out.kinds = append(out.kinds, kind)
			}
		}
	}
	if call.Result != nil {
		out.exit = call.Result.ExitCode
	}
	switch {
	case call.Result != nil && (call.Result.TimedOut || call.Result.Interrupted):
		out.state = toolInterrupted
	case call.IsError || out.exit != nil && *out.exit != 0:
		out.state = toolFailed
	case row.Kind == string(agent.EventToolCall) && call.Output == "" && call.Result == nil:
		out.state = toolUnanswered
	}
	return out
}

// MCP server names are user-defined. Only include the tool identifier.
var mcpHistoryName = regexp.MustCompile(`^mcp__([a-zA-Z0-9_.-]+?)__([a-zA-Z0-9_][a-zA-Z0-9_.-]{0,63})$`)

// Shell descriptions, search terms and provider titles can contain secrets.
func safeLabel(t chatwire.Tool) string {
	switch t.Kind {
	case toollabel.KindRead, toollabel.KindEdit:
		if workedOn(t) != "" {
			return t.Labels.Completed
		}
	case toollabel.KindShell:
		return "Shell command"
	case toollabel.KindMCP:
		if parts := mcpHistoryName.FindStringSubmatch(t.Name); parts != nil {
			if parts[1] == agent.ToolsServer && parts[2] == "chats_events" {
				return "RepoGo history"
			}
			return "MCP " + parts[2]
		}
		return "MCP"
	case "":
		return "Tool"
	}
	return string(t.Kind)
}

// workedOn is the name of the one file a read or an edit names, or "". A
// Codex patch carries it only in its label, so that is where it's read from.
func workedOn(t chatwire.Tool) string {
	if t.Labels == nil || t.Kind != toollabel.KindRead && t.Kind != toollabel.KindEdit {
		return ""
	}
	for _, verb := range []string{"Read ", "Edited ", "Deleted ", "Listed "} {
		name, ok := strings.CutPrefix(t.Labels.Completed, verb)
		if !ok || len(name) > 120 || strings.ContainsAny(name, "/\\\r\n") {
			continue
		}
		if name == t.File && name != "" || t.Name == "apply_patch" && strings.Contains(name, ".") && !strings.Contains(name, " ") {
			return name
		}
	}
	return ""
}

// joinResults folds each result into its call. It pairs in call order, even
// when parallel tools finish in another, and leaves rows as they were so a
// shorter page can be joined again.
func joinResults(rows []historyRow) []historyRow {
	out := make([]historyRow, 0, len(rows))
	pending := make(map[string]int)
	for _, row := range rows {
		switch row.kind {
		case string(agent.EventToolCall):
			if row.tool.callID != "" {
				pending[row.tool.callID] = len(out)
			}
		case string(agent.EventToolResult):
			if i, ok := pending[row.tool.callID]; ok {
				call := *out[i].tool
				if call.state == toolUnanswered || row.tool.state != "" {
					call.state = row.tool.state
				}
				if row.tool.exit != nil {
					call.exit = row.tool.exit
				}
				out[i].tool, out[i].last = &call, row.index
				delete(pending, row.tool.callID)
				continue
			}
		case string(agent.EventText), string(agent.EventTurnFailed):
		default:
			clear(pending)
		}
		out = append(out, row)
	}
	return out
}

func (t *historyTool) outcome() string {
	if t.exit != nil && *t.exit != 0 {
		return t.state + ", exit " + strconv.Itoa(*t.exit)
	}
	return t.state
}

func (t *historyTool) line() string {
	if t.state == "" {
		return t.label
	}
	return t.label + " (" + t.outcome() + ")"
}

// toolWork says what one call of a kind did, and several.
var toolWork = map[toollabel.Kind][2]string{
	toollabel.KindShell:    {"ran a command", "ran %d commands"},
	toollabel.KindCode:     {"ran code", "ran code %d times"},
	toollabel.KindRead:     {"read a file", "read %d files"},
	toollabel.KindEdit:     {"edited a file", "edited %d files"},
	toollabel.KindSearch:   {"searched the code", "ran %d searches"},
	toollabel.KindWeb:      {"used the web", "used the web %d times"},
	toollabel.KindFetch:    {"fetched a URL", "fetched %d URLs"},
	toollabel.KindBrowser:  {"used the browser", "used the browser %d times"},
	toollabel.KindMCP:      {"made an MCP call", "made %d MCP calls"},
	toollabel.KindSkill:    {"loaded a skill", "loaded %d skills"},
	toollabel.KindAgent:    {"used an agent", "used agents %d times"},
	toollabel.KindMessage:  {"sent a message", "sent %d messages"},
	toollabel.KindImage:    {"used an image", "used %d images"},
	toollabel.KindQuestion: {"asked the user", "asked the user %d times"},
}

// toolSummary is a run of calls in one line, as the chat sums them up, and
// where any that didn't succeed are: "Edited auth.go and ran 3 commands;
// failed at 12 (exit 1)".
func toolSummary(rows []historyRow) string {
	var order []toollabel.Kind
	counts := make(map[toollabel.Kind]int)
	files := make(map[toollabel.Kind][]string)
	var outcomes []string
	places := make(map[string][]string)
	calls := 0
	for _, row := range rows {
		t := row.tool
		if t.state != "" {
			if places[t.state] == nil {
				outcomes = append(outcomes, t.state)
			}
			at := strconv.Itoa(row.index)
			if t.exit != nil && *t.exit != 0 {
				at += " (exit " + strconv.Itoa(*t.exit) + ")"
			}
			places[t.state] = append(places[t.state], at)
		}
		if row.kind == string(agent.EventToolResult) {
			continue
		}
		calls++
		for _, kind := range t.kinds {
			if _, known := toolWork[kind]; !known {
				continue
			}
			if t.file != "" {
				if slices.Contains(files[kind], t.file) {
					continue
				}
				files[kind] = append(files[kind], t.file)
			}
			if counts[kind] == 0 {
				order = append(order, kind)
			}
			counts[kind]++
		}
	}
	var did []string
	for _, kind := range order {
		did = append(did, workDone(kind, counts[kind], files[kind]))
	}
	summary := "used " + plural(calls, "tool")
	switch n := len(did); {
	case calls == 0:
		summary = "finished an earlier call"
	case n > 1:
		summary = strings.Join(did[:n-1], ", ") + " and " + did[n-1]
	case n == 1:
		summary = did[0]
	}
	summary = strings.ToUpper(summary[:1]) + summary[1:]
	for _, state := range outcomes {
		summary += "; " + state + " at " + strings.Join(places[state], ", ")
	}
	return summary
}

// workDone names up to three edited files, since an edit is what the next
// agent most needs to find, and the file of a single read.
func workDone(kind toollabel.Kind, count int, files []string) string {
	most := 1
	verb := "read "
	if kind == toollabel.KindEdit {
		most, verb = 3, "edited "
	}
	if len(files) == 0 || kind == toollabel.KindRead && count > 1 {
		if count == 1 {
			return toolWork[kind][0]
		}
		return strings.ReplaceAll(toolWork[kind][1], "%d", strconv.Itoa(count))
	}
	named := files[:min(len(files), most)]
	text := verb + strings.Join(named, ", ")
	if rest := count - len(named); rest > 0 {
		text += " + " + plural(rest, "more file")
	}
	return text
}

func plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}
