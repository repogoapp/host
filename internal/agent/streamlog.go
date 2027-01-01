package agent

import (
	"encoding/json"
	"log/slog"
)

// About what one chats.streaming push covers, so the most text to come within
// it is the most a phone is handed at once.
const streamWindowMs = 150

// streamTiming is how a turn's text and thinking arrived: when, and how much,
// never what. Text that jumps on a phone came that way from the agent, or not.
type streamTiming struct {
	// Chunks is [ms since the turn started, characters, 1 for thinking].
	Chunks [][3]int64
	// Of the text alone. A pause is counted only inside one message, so a tool
	// call or a thought between two isn't one.
	Chars, FirstMs, MostAtOnce, LongestPauseMs int64
}

func timeStream(events []Event) streamTiming {
	var s streamTiming
	var start, last, inWindow int64
	oldest := 0
	for _, e := range events {
		thinking := int64(0)
		switch e.Kind {
		case EventTurnStarted:
			start = e.At
			continue
		case EventReasoning:
			thinking = 1
		case EventText:
		default:
			last = 0
			continue
		}
		chars := int64(len([]rune(e.Text)))
		s.Chunks = append(s.Chunks, [3]int64{e.At - start, chars, thinking})
		if thinking == 1 {
			last = 0
			continue
		}
		if s.Chars == 0 {
			s.FirstMs = e.At - start
		}
		s.Chars += chars
		if last != 0 {
			s.LongestPauseMs = max(s.LongestPauseMs, e.At-last)
		}
		inWindow += chars
		for ; s.Chunks[oldest][0] <= e.At-start-streamWindowMs; oldest++ {
			if s.Chunks[oldest][2] == 0 {
				inWindow -= s.Chunks[oldest][1]
			}
		}
		s.MostAtOnce = max(s.MostAtOnce, inWindow)
		last = e.At
	}
	return s
}

// logStream writes an ended turn's timing to the dev log server, which takes
// debug records; a release host writes none unless run with -v.
func (m *Manager) logStream(t *turn) {
	if !m.log.Enabled(t.ctx, slog.LevelDebug) {
		return
	}
	t.mu.Lock()
	status, events := t.status, t.events
	t.mu.Unlock()
	s := timeStream(events)
	if len(s.Chunks) == 0 {
		return
	}
	chunks, err := json.Marshal(s.Chunks)
	if err != nil {
		return
	}
	m.log.Debug("stream: turn timing", "turn", status.TurnID, "chat", status.ChatID,
		"agent", string(status.Agent), "model", status.Model, "chars", s.Chars, "first_ms", s.FirstMs,
		"most_at_once", s.MostAtOnce, "longest_pause_ms", s.LongestPauseMs,
		"chunks", string(chunks))
}
