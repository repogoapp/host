package store

import (
	"fmt"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/turnsummary"
)

// outlineMaxChars is a preview card's few lines: an outline holds every prompt
// of a chat, so each one's text is kept short.
const outlineMaxChars = 160

// Outline is every prompt in one chat, oldest first: the stops a chat's
// timeline jumps between, whether or not the device holds their rows.
type Outline struct {
	Prompts    []OutlinePrompt
	Generation int64
}

// OutlinePrompt is one prompt and the end of its reply, each on one line.
type OutlinePrompt struct {
	Index int `json:"index"`
	// Prompt is empty when it was attachments alone.
	Prompt string `json:"prompt"`
	// Reply is empty until the agent has written some.
	Reply string `json:"reply"`
}

func (s *Store) Outline(id ChatID) (out Outline, err error) {
	err = s.inRead(func(r reader) error {
		page, sid, err := header(r, id)
		if err != nil {
			return err
		}
		out = Outline{Prompts: []OutlinePrompt{}, Generation: page.Generation}
		rows, err := r.Query(`SELECT idx, kind, COALESCE(text, '') FROM events
			WHERE sid = ? AND kind IN (?, ?, ?) ORDER BY idx`,
			sid, string(agent.EventUserMessage), string(agent.EventText), string(agent.EventChatEvent))
		if err != nil {
			return fmt.Errorf("store: outline: %w", err)
		}
		defer rows.Close()

		// The last words before the next prompt are the answer; those before
		// them are often narration between tool calls.
		var reply string
		var inTurn bool
		endReply := func() {
			if n := len(out.Prompts); inTurn {
				out.Prompts[n-1].Reply = clipped(turnsummary.Text(reply), outlineMaxChars)
			}
			reply = ""
		}
		for rows.Next() {
			var idx int
			var kind, text string
			if err := rows.Scan(&idx, &kind, &text); err != nil {
				return fmt.Errorf("store: outline: %w", err)
			}
			if kind == string(agent.EventChatEvent) {
				if rangeMarker(text) {
					endReply()
					inTurn = false
				}
			} else if kind == string(agent.EventUserMessage) {
				endReply()
				inTurn = true
				prompt := clipped(previewOf(promptWords(text)), outlineMaxChars)
				out.Prompts = append(out.Prompts, OutlinePrompt{Index: idx, Prompt: prompt})
			} else if inTurn && text != "" {
				reply = text
			}
		}
		endReply()
		return rows.Err()
	})
	return out, err
}
