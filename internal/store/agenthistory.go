package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/errkind"
)

// HistoryQuery reads either an exact interval or a backward page. The caller
// comes from the live provider session, never from a requested chat.
type HistoryQuery struct {
	Version    string
	Before     *int
	Handoff    bool
	Start, End *int
}

const HistoryRows = 100

type HistoryRow struct {
	Message
	Agent       agent.Kind
	Own         bool
	Attachments []string
	Withheld    bool
}

type HistoryPage struct {
	Version    string
	Floor, End int
	Rows       []HistoryRow
	// The preceding visit is only a reference in a handoff.
	PreviousStart, PreviousEnd int
}

var staleHistory = errkind.New(errkind.Invalid, "history changed, refresh the outline")
var historyPending = errkind.New(errkind.Unavailable, "history not ready, retry after the session is bound")

// rememberedVisit is the last visit from before native joined the chat that
// its session holds, or -1. Only a forked session starts partway: it is a copy
// of the one that agent had then.
func rememberedVisit(visits []ChatSession, agents []agent.Kind, native ChatID) int {
	first := slices.IndexFunc(visits, func(v ChatSession) bool { return v.Session == native })
	if visits[first].StartIndex == 0 {
		return -1
	}
	for i := len(agents) - len(visits) + first - 1; i >= 0; i-- {
		if agents[i] == native.Kind() {
			return i
		}
	}
	return -1
}

// Resolve and authorize in the same snapshot as the rows. A former owner
// may still be the root alias, and may have continued outside this chat.
func (s *Store) AgentHistory(native ChatID, q HistoryQuery) (out HistoryPage, err error) {
	kind, session, err := native.parts()
	if err != nil {
		return out, historyPending
	}
	err = s.inRead(func(r reader) error {
		var id ChatID
		err := r.QueryRow(`SELECT chat_id FROM state.chat_sessions WHERE agent=? AND session_id=? AND end_idx IS NULL`, kind, session).Scan(&id)
		if errors.Is(err, sql.ErrNoRows) {
			return errkind.ErrDenied
		}
		if err != nil {
			return err
		}
		visits, err := chatSessions(r, id)
		if err != nil {
			return err
		}
		head := len(visits) - 1
		if visits[head].Session != native || visits[head].EndIndex != nil {
			return errkind.ErrDenied
		}
		page, sid, err := header(r, visits[0].Session)
		if err != nil {
			return err
		}
		cuts, err := visitStarts(r, sid)
		if err != nil {
			return err
		}
		// A fork's file holds visits from before its first range, unless it was lost.
		agents := Visits(visits)
		past := len(cuts) - len(visits)
		if past != 0 && past != len(visits[0].Before) {
			return historyPending
		}
		agents = agents[len(agents)-len(cuts):]
		remembered := rememberedVisit(visits, agents, native)
		own := func(visit int) bool {
			return visit == remembered || visit >= past && visits[visit-past].Session == native
		}
		if q.Handoff && head > 0 {
			page.EventCount = cuts[past+head] - 1
			for i := past + head - 1; i >= 0; i-- {
				if own(i) && cuts[i+1]-1 > cuts[i] {
					out.PreviousStart, out.PreviousEnd = cuts[i], cuts[i+1]-1
					out.Floor = cuts[i+1]
					break
				}
			}
		}
		out.End, out.Version, err = historyVersion(r, sid, s.epoch, id, head, page, q.Version)
		if err != nil {
			return err
		}
		if q.Before != nil {
			if *q.Before <= out.Floor || *q.Before > out.End || q.Version == "" {
				return ErrInvalid
			}
			out.End = *q.Before
		}
		start := max(out.Floor, out.End-HistoryRows)
		if q.Start != nil || q.End != nil {
			if q.Start == nil || q.End == nil || q.Version == "" || q.Before != nil || q.Handoff ||
				*q.Start < 0 || *q.Start >= *q.End || *q.End > out.End || *q.End-*q.Start > HistoryRows {
				return ErrInvalid
			}
			start, out.End = *q.Start, *q.End
		}
		if start > out.End {
			return staleHistory
		}
		rows, err := r.Query(historySelect, sid, start, out.End)
		if err != nil {
			return err
		}
		defer rows.Close()
		pos := 0
		out.Rows = make([]HistoryRow, 0, out.End-start)
		for rows.Next() {
			var m Message
			var withheld bool
			if err := rows.Scan(&m.Index, &m.Kind, &withheld, &m.Text, &m.Tool); err != nil {
				return err
			}
			if m.Index != start+len(out.Rows) {
				return staleHistory
			}
			for pos < past+head && cuts[pos+1] <= m.Index {
				pos++
			}
			item := HistoryRow{Message: m, Agent: agents[pos], Own: own(pos)}
			switch agent.EventKind(m.Kind) {
			case agent.EventUserMessage:
				words, links := splitAttachments(m.Text)
				item.Text = words
				if answers := questionAnswers(words); answers != "" {
					item.Text = answers
				}
				for _, file := range links {
					item.Attachments = append(item.Attachments, file.name)
				}
			case agent.EventChatEvent:
				var marker ChatEvent
				if json.Unmarshal([]byte(m.Text), &marker) != nil {
					return staleHistory
				}
				item.Kind = string(marker.Type)
				item.Text = ""
				if marker.Type == ChatEventSwitch && pos < past+head {
					item.Text = string(agents[pos+1])
				}
			}
			item.Withheld = withheld
			out.Rows = append(out.Rows, item)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(out.Rows) != out.End-start {
			return staleHistory
		}
		return nil
	})
	return out, err
}

// Use the stored chain at the snapshot end. An append leaves it intact,
// while late tool output can change it without changing the phone generation.
func historyVersion(r reader, sid int64, epoch string, id ChatID, head int, p Page, version string) (int, string, error) {
	end := p.EventCount
	if version != "" {
		n, _, ok := strings.Cut(version, ".")
		count, err := strconv.Atoi(n)
		if !ok || err != nil || count < 0 || count > end {
			return 0, "", staleHistory
		}
		end = count
	}
	chain := emptyChain
	if end > 0 {
		if err := r.QueryRow("SELECT chain FROM events WHERE sid=? AND idx=?", sid, end-1).Scan(&chain); err != nil {
			return 0, "", staleHistory
		}
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%d/%d/%d/%d", epoch, id, head, p.Generation, end, chain)))
	token := fmt.Sprintf("%d.%x", end, sum[:16])
	if version != "" && version != token {
		return 0, "", staleHistory
	}
	return end, token, nil
}

// Native offsets omit host events, including forks interleaved by time.
func visitStarts(r reader, sid int64) ([]int, error) {
	cuts := []int{0}
	rows, err := r.Query(`SELECT idx FROM events WHERE sid=? AND kind=? AND json_extract(text,'$.type')=? ORDER BY idx`, sid, agent.EventChatEvent, ChatEventSwitch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var idx int
		if err := rows.Scan(&idx); err != nil {
			return nil, err
		}
		cuts = append(cuts, idx+1)
	}
	return cuts, rows.Err()
}

// Bound individual values before decoding. Large raw outputs and reasoning
// never need to leave SQLite for a history read.
const historySelect = `SELECT idx,kind,
 CASE WHEN length(CAST(text AS BLOB))>65536 OR length(CAST(tool AS BLOB))>65536 THEN 1 ELSE 0 END,
 CASE WHEN kind IN ('user_message','text','chat_event') AND length(CAST(text AS BLOB))<=65536 THEN text ELSE '' END,
 CASE WHEN kind IN ('tool_call','tool_result') AND length(CAST(tool AS BLOB))<=65536 THEN tool ELSE '' END
 FROM events WHERE sid=? AND idx>=? AND idx<? ORDER BY idx`
