package main

import (
	"strconv"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
)

// Compare identical prompt positions and page boundaries, with one text
// row in the single transcript taking the place of the divider.
func BenchmarkChatHistory(b *testing.B) {
	const alias, target store.ChatID = "claude:abc", "codex:xyz"
	rows := make([]agent.Event, 206)
	for i := range rows {
		rows[i] = agent.Event{Kind: agent.EventText, Text: "row " + strconv.Itoa(i), At: int64(i + 1)}
	}
	for _, i := range []int{0, 57, 121, 169} {
		rows[i].Kind = agent.EventUserMessage
	}
	entry := func(id store.ChatID, events []agent.Event) store.Entry {
		return store.Entry{Meta: session.Meta{Agent: id.Kind(), ID: id.SessionID(), UpdatedAt: time.UnixMilli(500), SizeBytes: int64(len(events))}, Events: events}
	}
	for _, name := range []string{"Single", "Joined"} {
		b.Run(name, func(b *testing.B) {
			db, err := store.Open(b.TempDir())
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			first := entry(alias, rows)
			if name == "Joined" {
				first = entry(alias, rows[:120])
			}
			if err := db.SyncBatch([]store.Entry{first}); err != nil {
				b.Fatal(err)
			}
			id, err := db.ResolveChatID(alias)
			if err != nil {
				b.Fatal(err)
			}
			src := map[store.ChatID]store.Entry{alias: first, target: entry(target, rows[121:])}
			if name == "Joined" {
				if err := db.CommitSwitch(id, chatswitch.Head{Agent: alias.Kind()}, target, time.UnixMilli(121), src, nil); err != nil {
					b.Fatal(err)
				}
			}
			b.Run("PageAndOutline", func(b *testing.B) {
				for b.Loop() {
					page, err := db.Tail(alias, 40)
					if err != nil || page.FirstIndex != 121 {
						b.Fatalf("tail %d: %v", page.FirstIndex, err)
					}
					if page, err = db.Before(alias, page.FirstIndex, 120); err != nil || page.FirstIndex != 0 {
						b.Fatalf("before %d: %v", page.FirstIndex, err)
					}
					if out, err := db.Outline(alias); err != nil || len(out.Prompts) != 4 {
						b.Fatalf("outline: %v", err)
					}
				}
			})
			b.Run("Reimport", func(b *testing.B) {
				for b.Loop() {
					if name == "Joined" {
						err = db.SyncJoined(id, 1, src)
					} else {
						err = db.SyncBatch([]store.Entry{first})
					}
					if err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}

// One switch includes its durable cut and both delivery-state writes.
// Rotate the temporary store so each sample has at most 49 earlier joins.
func BenchmarkChatSwitch(b *testing.B) {
	var db *store.Store
	defer func() {
		if db != nil {
			db.Close()
		}
	}()
	var i int
	rows := make([]agent.Event, 120)
	for j := range rows {
		rows[j] = agent.Event{Kind: agent.EventText, Text: "row " + strconv.Itoa(j)}
	}
	rows[0].Kind = agent.EventUserMessage
	for b.Loop() {
		b.StopTimer()
		if i%50 == 0 {
			if db != nil {
				db.Close()
			}
			next, err := store.Open(b.TempDir())
			if err != nil {
				b.Fatal(err)
			}
			db = next
		}
		i++
		name := strconv.Itoa(i)
		alias := store.ChatID(agent.ChatID(agent.KindCodex, name))
		dest := store.ChatID(agent.ChatID(agent.KindClaude, name))
		at := time.Now()
		a := store.Entry{Meta: session.Meta{Agent: alias.Kind(), ID: name, UpdatedAt: at}, Events: rows}
		if err := db.SyncBatch([]store.Entry{a}); err != nil {
			b.Fatal(err)
		}
		id, err := db.ResolveChatID(alias)
		if err != nil {
			b.Fatal(err)
		}
		src := map[store.ChatID]store.Entry{alias: a, dest: {Meta: session.Meta{Agent: dest.Kind(), ID: name, UpdatedAt: at}}}
		key := store.SwitchKey{Scope: "device:test", Key: name, Hash: make([]byte, 32)}
		attempt := store.SwitchAttempt{Key: key, TurnID: name}
		r := store.SwitchReceipt{ChatID: id, Position: 1, TurnID: name, Delivery: store.SwitchUnsent}

		b.StartTimer()
		if err := db.CommitSwitch(id, chatswitch.Head{Agent: alias.Kind()}, dest, at, src, &attempt); err != nil {
			b.Fatal(err)
		}
		r, err = db.AdvanceSwitch(key, r, store.SwitchUncertain)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := db.AdvanceSwitch(key, r, store.SwitchAccepted); err != nil {
			b.Fatal(err)
		}
	}
}
