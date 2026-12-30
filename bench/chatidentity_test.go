package main

import (
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/sqlitedb"
	"github.com/repogoapp/host/internal/store"
)

// Measure the first import separately from the work repeated on a warm cache.
func BenchmarkChatIdentity(b *testing.B) {
	entries := make([]store.Entry, 2000)
	for i := range entries {
		entries[i] = store.Entry{
			Meta:   session.Meta{Agent: agent.KindClaude, ID: strconv.Itoa(i), UpdatedAt: time.UnixMilli(int64(i + 1))},
			Events: []agent.Event{{Kind: agent.EventUserMessage, Text: "hello"}},
		}
	}
	dir := b.TempDir()
	open := func(b *testing.B) *store.Store {
		db, err := store.Open(dir)
		if err != nil {
			b.Fatal(err)
		}
		return db
	}
	b.Run("Import", func(b *testing.B) {
		for b.Loop() {
			b.StopTimer()
			db, err := store.Open(b.TempDir())
			if err != nil {
				b.Fatal(err)
			}
			b.StartTimer()
			if err := db.SyncBatch(entries); err != nil {
				b.Fatal(err)
			}
			b.StopTimer()
			db.Close()
			b.StartTimer()
		}
	})
	db := open(b)
	if err := db.SyncBatch(entries); err != nil {
		b.Fatal(err)
	}
	db.Close()
	b.Run("Upgrade", func(b *testing.B) {
		for b.Loop() {
			b.StopTimer()
			state := sqlitedb.Open(filepath.Join(dir, store.StateFile))
			if _, err := state.Exec(`DROP TABLE IF EXISTS chat_sessions`); err != nil {
				b.Fatal(err)
			}
			state.Close()
			b.StartTimer()
			open(b).Close()
		}
	})
	b.Run("Reopen", func(b *testing.B) {
		for b.Loop() {
			open(b).Close()
		}
	})
	db = open(b)
	defer db.Close()
	b.Run("List", func(b *testing.B) {
		for b.Loop() {
			if _, err := db.Chats(store.ChatQuery{Limit: 50}); err != nil {
				b.Fatal(err)
			}
		}
	})
	const alias store.ChatID = "claude:999"
	assigned, err := db.ResolveChatID(alias)
	if err != nil {
		b.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		id   store.ChatID
	}{{"OpenChat", alias}, {"OpenAssigned", assigned}} {
		b.Run(tc.name, func(b *testing.B) {
			for b.Loop() {
				id, err := db.ChatAlias(tc.id)
				if err != nil {
					b.Fatal(err)
				}
				if _, _, _, err := db.Open(id, nil, 40); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("CurrentSession", func(b *testing.B) {
		for b.Loop() {
			if _, err := db.CurrentSession(alias); err != nil {
				b.Fatal(err)
			}
		}
	})
}
