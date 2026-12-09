package host

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/chatlive"
	"github.com/repogoapp/host/internal/chatwire"
	"github.com/repogoapp/host/internal/push"
	"github.com/repogoapp/host/internal/release"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/turnsummary"
)

// A turn's end arrives with the agent's stream, before the transcript file
// its rows are saved from is read. Sent at once, the end alert carried a reply
// without its last message, and woke the app to fetch rows that weren't there
// yet (2026-12-08: 3 of 4 turns), so the alert waits for the final message.
const (
	// replyWait is how long the alert waits; replyPoll how often it looks.
	replyWait = 4 * time.Second
	replyPoll = 150 * time.Millisecond
	// replyTail is how many of the chat's newest rows the prompt is looked
	// for in, and so the most rows a reply holds.
	replyTail = 400
)

// turnReply is a finished turn's rows for its end alert to carry
// (push.Reply's JSON): once the turn's final message is saved, the rows after
// its prompt. Nil for a turn that failed or was stopped, whose rows aren't
// saved within replyWait, or whose prompt is further back than replyTail.
func (h *Host) turnReply(at chatlive.Attention) json.RawMessage {
	if at.Kind != chatlive.AttentionFinished || h.Services.Wire == nil {
		return nil
	}
	id := store.ChatID(at.ChatID)
	final := strings.TrimSpace(turnsummary.Strip(at.Final))
	started := time.Now()
	for {
		reply := h.savedReply(id, final)
		if waited := time.Since(started); reply != nil || waited >= replyWait {
			if release.IsDev() {
				h.log.Info("push: turn reply", "chat", at.ChatID, "saved", reply != nil, "waitedMs", waited.Milliseconds())
			}
			return reply
		}
		select {
		case <-h.ctx.Done():
			return nil
		case <-time.After(replyPoll):
		}
	}
}

// savedReply is the turn's rows once its last saved text is final, nil until
// then: the rows after the last prompt, or from the row where the agent began
// a turn of its own, as chats.messages answers from there.
func (h *Host) savedReply(id store.ChatID, final string) json.RawMessage {
	tail, _, _, err := h.db.Open(id, nil, replyTail)
	if err != nil {
		return nil
	}
	rows := h.Services.Wire.Page(tail).Events
	start := -1
	for i := len(rows) - 1; i >= 0 && start < 0; i-- {
		switch rows[i].Kind {
		case "user_message":
			start = i + 1
		case "agent_turn":
			start = i
		}
	}
	if start < 0 || start >= len(rows) || !endsWith(rows[start:], final) {
		return nil
	}
	page, err := h.db.Messages(id, rows[start].Index, replyTail)
	if err != nil || len(page.Events) == 0 {
		return nil
	}
	reply, err := json.Marshal(push.Reply{
		CacheEpoch: tail.CacheEpoch, HostVersion: release.Version, Page: h.Services.Wire.Page(page),
	})
	if err != nil {
		return nil
	}
	return reply
}

// endsWith is whether the turn's last text row is final: the final message
// is saved. A turn with no final text counts as saved once it has rows.
func endsWith(rows []chatwire.Message, final string) bool {
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Kind == "text" {
			return final == "" || strings.TrimSpace(rows[i].Text) == final
		}
	}
	return final == ""
}
