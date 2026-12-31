package acp

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatsync"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/testwait"
)

// ranWith is a chat's row's settings.
func ranWith(t *testing.T, db *store.Store, id string) session.Settings {
	t.Helper()
	chat, err := db.Info(store.ChatID(id))
	if err != nil {
		t.Fatal(err)
	}
	return session.Settings{PermissionMode: agent.PermissionMode(chat.PermissionMode), Mode: chat.Mode, ReasoningLevel: chat.ReasoningLevel, FastMode: chat.FastMode}
}

// A cache built again from the chats' files has each chat's permission, mode
// and effort as its last turn left them, or a chat in Full access would ask.
func TestARebuiltCacheKeepsWhatAChatRunsWith(t *testing.T) {
	// A chat run in a temp folder isn't listed.
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	plan := agent.TurnConfig{PermissionMode: agent.PermissionApprovalRequired, Mode: "plan", ReasoningLevel: "low"}
	full := agent.TurnConfig{PermissionMode: agent.PermissionFullAccess, ReasoningLevel: "high", FastMode: true}
	for name, env := range map[string]string{"an agent that names its model": "REPOGO_FAKE_ACP_MODELS=1", "one that doesn't": "REPOGO_FAKE_ACP_MODELS=0"} {
		t.Run(name, func(t *testing.T) {
			p := provider(t, t.TempDir(), env)
			cache, log := t.TempDir(), slog.New(slog.DiscardHandler)
			var db *store.Store
			var sync *chatsync.Syncer
			open := func() {
				t.Helper()
				var err error
				if db, err = store.Open(cache); err != nil {
					t.Fatal(err)
				}
				sync = chatsync.New(session.NewStore(p.Sessions()), db, log)
				sync.Once(t.Context())
			}
			open()
			t.Cleanup(func() { db.Close() })

			var chat string
			for _, step := range []struct {
				turn string
				cfg  agent.TurnConfig
				want agent.TurnConfig
			}{
				{"plan mode", plan, plan},
				{"full access", full, full},
				{"names none", agent.TurnConfig{}, full},
			} {
				mgr := agent.NewManager(log, agent.Hooks{Session: func(agent.TurnStatus) {}, Status: sync.ObserveTurn}, p)
				sent, err := mgr.Send(agent.TurnRequest{Agent: p.Kind(), Cwd: dir, SessionID: chat, Prompt: "hello", Config: step.cfg})
				if err != nil {
					t.Fatal(err)
				}
				testwait.For(t, "the turn's end", func() bool { return mgr.ActiveChats() == 0 })
				done, err := mgr.Status(sent.TurnID)
				if err != nil || done.Error != "" {
					t.Fatalf("%s: %+v, %v", step.turn, done, err)
				}
				chat = done.SessionID
				sync.Once(t.Context())
				id, want := agent.ChatID(p.Kind(), chat), session.SettingsOf(step.want)
				if got := ranWith(t, db, id); !same(got, want) {
					t.Fatalf("%s: the chat runs with %+v, want %+v", step.turn, got, want)
				}

				db.Close()
				for _, suffix := range []string{"", "-wal", "-shm"} {
					if err := os.Remove(filepath.Join(cache, store.CacheFile+suffix)); err != nil && !os.IsNotExist(err) {
						t.Fatal(err)
					}
				}
				open()
				if got := ranWith(t, db, id); !same(got, want) {
					t.Fatalf("%s: rebuilt with %+v, want %+v", step.turn, got, want)
				}
			}
		})
	}
}

func same(a, b session.Settings) bool {
	return a.PermissionMode == b.PermissionMode && a.Mode == b.Mode && a.ReasoningLevel == b.ReasoningLevel &&
		a.FastMode != nil && b.FastMode != nil && *a.FastMode == *b.FastMode
}
