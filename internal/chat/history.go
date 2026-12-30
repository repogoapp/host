package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/chatwire"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/turnsummary"
)

type HistoryRequest struct {
	Mode    string `json:"mode,omitempty" doc:"outline (default) or events"`
	Scope   string `json:"scope,omitempty" doc:"Outline only. all (default) or handoff for work missed before the current visit"`
	Version string `json:"version,omitempty" doc:"Copy from the outline for events or older pages"`
	Before  *int   `json:"before_index,omitempty" doc:"Copy from the outline to read the page before it"`
	Limit   int    `json:"limit,omitempty" doc:"Outline turns, default 10, maximum 25"`
	Start   *int   `json:"start,omitempty" doc:"Events only. First index, as printed in brackets"`
	End     *int   `json:"end,omitempty" doc:"Events only. Last index, as printed in brackets, up to 100 from start"`
}

// Reject accidental chat selectors instead of answering for a different chat.
func (q *HistoryRequest) UnmarshalJSON(raw []byte) error {
	type request HistoryRequest
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	return d.Decode((*request)(q))
}

// HistoryTranscript is the chat as its user reads it: whole messages, with a
// line for each run of tool calls and the indexes that open it.
type HistoryTranscript string

const (
	historyBytes = 32 << 10
	// One message always leaves room for its heading and the page's cursors.
	messageBytes = historyBytes / 2
)

// historyRow is a stored row as the transcript shows it, already masked. last
// is its result's index, for a call that has one.
type historyRow struct {
	index, last int
	kind        string
	agent       agent.Kind
	own         bool
	text        string
	tool        *historyTool
}

func (s *Service) History(ctx context.Context, native store.ChatID, q HistoryRequest, wire *chatwire.Builder) (out HistoryTranscript, err error) {
	if q.Mode == "" {
		q.Mode = "outline"
	}
	detail := q.Mode == "events"
	query := store.HistoryQuery{Version: q.Version, Before: q.Before, Handoff: q.Scope == "handoff", Start: q.Start}
	if detail {
		if q.Version == "" || q.Start == nil || q.End == nil || q.Scope != "" || q.Limit != 0 || q.Before != nil {
			return "", errkind.ErrInvalid.Errorf("events needs version, start and end only")
		}
		if *q.Start < 0 || *q.Start > *q.End || *q.End-*q.Start >= store.HistoryRows {
			return "", errkind.ErrInvalid.Errorf("request 1 to %d indexes, start to end", store.HistoryRows)
		}
		end := *q.End + 1
		query.End = &end
	} else if q.Mode != "outline" || q.Scope != "" && q.Scope != "all" && q.Scope != "handoff" || q.Start != nil || q.End != nil || q.Limit < 0 || q.Limit > 25 || (q.Before != nil) != (q.Version != "") {
		return "", errkind.ErrInvalid.Errorf("outline accepts scope all or handoff, limit 1-25, and a before_index with version")
	}
	if q.Limit == 0 {
		q.Limit = 10
	}
	started := time.Now()
	more := false
	if s.d.Log != nil {
		defer func() {
			s.d.Log.Debug("handoff: history", "mode", q.Mode, "scope", q.Scope, "bytes", len(out), "more", more, "ok", err == nil, "elapsed_us", time.Since(started).Microseconds())
		}()
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	page, err := s.d.Cache.AgentHistory(native, query)
	if err != nil {
		return "", err
	}
	if !detail {
		page.Rows = recentTurns(page.Rows, q.Limit)
	}
	var mask func(string) string
	if s.d.Redact != nil {
		mask = s.d.Redact.Text
	}
	rows := make([]historyRow, 0, len(page.Rows))
	for _, row := range page.Rows {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		if shown, ok := readRow(row, wire, mask); ok {
			rows = append(rows, shown)
		}
	}
	// The outline keeps its newest rows and events its first ones. Cutting
	// before results join their calls keeps a result past the cut unread.
	return fitted(len(rows), func(n int) HistoryTranscript {
		head := "version: " + page.Version + "\n"
		if detail {
			if more = n < len(rows); more {
				head += fmt.Sprintf("continue: start %d\n", rows[n].index)
			}
			return HistoryTranscript(head + transcript(rows[:n], true))
		}
		cut := len(rows) - n
		first := page.Floor
		if cut > 0 {
			first = rows[cut].index
		} else if len(page.Rows) > 0 {
			first = page.Rows[0].Index
		}
		if more = first > page.Floor; more {
			head += fmt.Sprintf("older: before_index %d\n", first)
		}
		if page.PreviousEnd > page.PreviousStart {
			head += fmt.Sprintf("your earlier turns: %s, read them with scope all\n", span(page.PreviousStart, page.PreviousEnd-1))
		}
		return HistoryTranscript(head + transcript(rows[cut:], false))
	})
}

// fitted is the page with the most of n rows that stays within historyBytes.
func fitted(n int, page func(int) HistoryTranscript) (HistoryTranscript, error) {
	out := page(n)
	if len(out) <= historyBytes {
		return out, nil
	}
	low, high := 1, n-1
	for low < high {
		if mid := (low + high + 1) / 2; len(page(mid)) <= historyBytes {
			low = mid
		} else {
			high = mid - 1
		}
	}
	if out = page(low); len(out) > historyBytes {
		return "", errkind.ErrInvalid
	}
	return out, nil
}

func recentTurns(rows []store.HistoryRow, limit int) []store.HistoryRow {
	for i := len(rows) - 1; i >= 0; i-- {
		switch agent.EventKind(rows[i].Kind) {
		case agent.EventUserMessage, agent.EventAgentTurn:
			limit--
			if limit == 0 {
				return rows[i:]
			}
		}
	}
	return rows
}

// readRow is false for a row the chat doesn't show, such as reasoning.
func readRow(row store.HistoryRow, wire *chatwire.Builder, mask func(string) string) (historyRow, bool) {
	out := historyRow{index: row.Index, last: row.Index, kind: row.Kind, agent: row.Agent, own: row.Own}
	switch agent.EventKind(row.Kind) {
	case agent.EventUserMessage:
		out.text = message(row.Text, row.Withheld, mask)
		if files := attached(row.Attachments, mask); files != "" {
			out.text = strings.TrimPrefix(out.text+"\nattached: "+files, "\n")
		}
	case agent.EventText:
		out.text = message(turnsummary.Strip(row.Text), row.Withheld, mask)
		return out, out.text != ""
	case agent.EventToolCall, agent.EventToolResult:
		out.tool = readTool(row, wire, mask)
	case agent.EventKind(store.ChatEventSwitch):
		out.text = "switched from " + string(row.Agent) + " to " + row.Text
	case agent.EventKind(store.ChatEventFork):
		out.text = "forked from another chat"
	case agent.EventKind(store.ChatEventMissing):
		out.text = "some history is missing here"
	case agent.EventAgentTurn:
		out.text = string(row.Agent) + " started a turn on its own"
	case agent.EventTurnFailed:
		out.text = string(row.Agent) + "'s turn failed"
	default:
		return out, false
	}
	return out, true
}

// A message can quote a transcript, so its lines must not read as headings.
var quotedHeading = regexp.MustCompile(`(?m)^\[\d`)

func message(text string, withheld bool, mask func(string) string) string {
	if withheld {
		return "(message too long to show)"
	}
	text = quotedHeading.ReplaceAllString(strings.TrimSpace(chatswitch.Masked(text, mask)), `\$0`)
	if len(text) <= messageBytes {
		return text
	}
	n := messageBytes
	for !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n] + "\n(message cut short here)"
}

func attached(files []string, mask func(string) string) string {
	const most = 8
	names := make([]string, 0, most+1)
	for i, file := range files {
		if i == most {
			names = append(names, fmt.Sprintf("%d more", len(files)-most))
			break
		}
		name := chatswitch.Masked(path.Base(strings.ReplaceAll(file, "\\", "/")), mask)
		names = append(names, strings.ToValidUTF8(name[:min(len(name), 100)], ""))
	}
	return strings.Join(strings.Fields(strings.Join(names, ", ")), " ")
}

// transcript lists each tool call on its own line when detail is set, and
// otherwise sums up each run of them, as the chat does.
func transcript(rows []historyRow, detail bool) string {
	var b strings.Builder
	rows = joinResults(rows)
	inTools := false
	for i := 0; i < len(rows); i++ {
		row := rows[i]
		if !inTools || row.tool == nil {
			b.WriteByte('\n')
		}
		inTools = row.tool != nil
		who := string(row.agent)
		if row.own {
			who += " (you)"
		}
		switch {
		case inTools && detail:
			fmt.Fprintf(&b, "[%s] %s: %s\n", span(row.index, row.last), who, row.tool.line())
		case inTools:
			first := i
			for i+1 < len(rows) && rows[i+1].tool != nil {
				i++
				row.last = max(row.last, rows[i].last)
			}
			fmt.Fprintf(&b, "[%s] %s: %s\n", span(row.index, row.last), who, toolSummary(rows[first:i+1]))
		case row.kind == string(agent.EventUserMessage):
			fmt.Fprintf(&b, "[%d] user\n%s\n", row.index, row.text)
		case row.kind == string(agent.EventText):
			fmt.Fprintf(&b, "[%d] %s\n%s\n", row.index, who, row.text)
		default:
			fmt.Fprintf(&b, "[%d] %s\n", row.index, row.text)
		}
	}
	if len(rows) == 0 {
		return "\nNothing to show here.\n"
	}
	return b.String()
}

func span(first, last int) string {
	if first == last {
		return fmt.Sprint(first)
	}
	return fmt.Sprintf("%d-%d", first, last)
}
