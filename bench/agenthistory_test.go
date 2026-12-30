package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chat"
	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/chatwire"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/testhost"
)

func BenchmarkAgentHistory(b *testing.B) {
	for _, n := range []int{40, 4000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			h := testhost.New(b)
			db := h.Config.Store
			const first, head store.ChatID = "claude:one", "codex:two"
			entry := func(id store.ChatID) store.Entry {
				return store.Entry{Meta: session.Meta{Agent: id.Kind(), ID: id.SessionID(), Cwd: h.Root, UpdatedAt: time.Now()}}
			}
			a := entry(first)
			for i := 0; i < n; i += 4 {
				call := fmt.Sprint(i)
				a.Events = append(a.Events, agent.Event{Kind: agent.EventUserMessage, Text: "Check the change."},
					agent.Event{Kind: agent.EventToolCall, Tool: &agent.ToolCall{Name: "read", CallID: call, Input: json.RawMessage(`{"path":"main.go"}`)}},
					agent.Event{Kind: agent.EventToolResult, Tool: &agent.ToolCall{CallID: call, Output: "file"}},
					agent.Event{Kind: agent.EventText, Text: "I checked the change."})
			}
			if err := db.SyncBatch([]store.Entry{a}); err != nil {
				b.Fatal(err)
			}
			id, err := db.ResolveChatID(first)
			if err != nil {
				b.Fatal(err)
			}
			if err := db.CommitSwitch(id, chatswitch.Head{Agent: first.Kind()}, head, time.Now(), map[store.ChatID]store.Entry{first: a, head: entry(head)}, nil); err != nil {
				b.Fatal(err)
			}
			wire := chatwire.New(nil)
			q := chat.HistoryRequest{Scope: "handoff"}
			out, err := h.Config.Chats.History(b.Context(), head, q, wire)
			if turns := strings.Count(string(out), "] user\n"); err != nil || turns != 10 {
				b.Fatalf("%d %v", turns, err)
			}
			for b.Loop() {
				if _, err := h.Config.Chats.History(b.Context(), head, q, wire); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(len(out)), "bytes/reply")
		})
	}
}
