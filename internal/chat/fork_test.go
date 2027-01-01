package chat_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agents/claude"
	"github.com/repogoapp/host/internal/chat"
	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/chatsync"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/host"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/testhost"
)

// onlyProject is the one folder a chat may go to.
type onlyProject string

func (p onlyProject) Contain(path string) (string, error) {
	if path != string(p) {
		return "", errkind.ErrDenied
	}
	return path, nil
}

// forkable is a chat service over a real Claude transcript, claude:sess-1,
// forked by Claude's own provider. more are the lines its transcript goes on with.
func forkable(t *testing.T, more ...string) (*chat.Service, *recorder, *chatsync.Syncer) {
	t.Helper()
	var root string
	th := testhost.New(t, func(c *host.Config) { root = c.ProviderRoot })
	dir := filepath.Join(root, "claude", "projects", "-srv-demo")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	transcript := `{"type":"user","uuid":"u1","sessionId":"sess-1","cwd":"/srv/demo","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"fix the login"}}` + "\n" +
		`{"type":"custom-title","customTitle":"Login","sessionId":"sess-1"}` + "\n"
	for _, line := range more {
		transcript += line + "\n"
	}
	if err := os.WriteFile(filepath.Join(dir, "sess-1.jsonl"), []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	d := th.ChatDeps
	provider := claude.New(agent.Dependencies{Root: root})
	// A project outside the temporary folders, whose chats are never listed.
	d.Files = onlyProject("/srv/other")
	rec := &recorder{fork: func(req agent.ForkRequest) (string, error) { return provider.Fork(t.Context(), req) }}
	d.Sender = rec
	svc, err := chat.New(d)
	if err != nil {
		t.Fatal(err)
	}
	d.Sync.Once(t.Context())
	return svc, rec, d.Sync
}

func TestForkCopiesTheChatAndSendsIntoTheCopy(t *testing.T) {
	svc, rec, _ := forkable(t)
	f, err := svc.Fork(t.Context(), "claude:sess-1", "phone", chat.Turn{Prompt: "try it another way"}, chat.ForkTo{})
	if err != nil || f.SendErr != nil {
		t.Fatal(err, f.SendErr)
	}
	if f.ChatID == "claude:sess-1" || f.Turn.TurnID != "turn-1" || rec.last.ChatID != string(f.ChatID) ||
		rec.last.SessionID != f.ChatID.SessionID() || rec.last.Cwd != "/srv/demo" {
		t.Fatalf("forked %+v, sent %+v", f, rec.last)
	}
	copied, err := svc.Info(f.ChatID)
	if err != nil || copied.Title != "Login (fork)" || copied.Status.Active() {
		t.Fatalf("fork is %+v, %v", copied, err)
	}
	page, err := svc.Messages(f.ChatID, chat.Page{Tail: true, Limit: 10})
	if err != nil || len(page.Events) != 2 || page.Events[0].Text != "fix the login" ||
		page.Events[1].Kind != string(agent.EventChatEvent) ||
		page.Events[1].Text != `{"type":"fork","data":{"from_chat":"claude:sess-1","mid_reply":false}}` {
		t.Fatalf("fork opens with %+v, %v", page.Events, err)
	}
	if original, _ := svc.Info("claude:sess-1"); original.Title != "Login" {
		t.Fatalf("the original is now %q", original.Title)
	}
	// A fork of a fork is marked once.
	again, err := svc.Fork(t.Context(), f.ChatID, "phone", chat.Turn{}, chat.ForkTo{})
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := svc.Info(again.ChatID); c.Title != "Login (fork)" || again.Turn.TurnID != "" || rec.n != 1 {
		t.Fatalf("fork without a message: %+v titled %q, %d turns", again, c.Title, rec.n)
	}
}

// A fork given a project runs there, and one given any other folder isn't made.
func TestForkIntoAnotherFolder(t *testing.T) {
	svc, rec, _ := forkable(t)
	const into = "/srv/other"
	f, err := svc.Fork(t.Context(), "claude:sess-1", "phone", chat.Turn{Prompt: "go"}, chat.ForkTo{Cwd: into})
	if err != nil || f.SendErr != nil || rec.last.Cwd != into {
		t.Fatalf("sent in %q, want %q: %v, %v", rec.last.Cwd, into, err, f.SendErr)
	}
	for id, want := range map[store.ChatID]string{f.ChatID: into, "claude:sess-1": "/srv/demo"} {
		if c, err := svc.Info(id); err != nil || c.CWD != want {
			t.Errorf("%s is in %q, want %q: %v", id, c.CWD, want, err)
		}
	}
	rec.fork = func(agent.ForkRequest) (string, error) { t.Fatal("forked"); return "", nil }
	if _, err := svc.Fork(t.Context(), "claude:sess-1", "phone", chat.Turn{}, chat.ForkTo{Cwd: "/srv/unknown"}); !errors.Is(err, errkind.ErrDenied) {
		t.Errorf("fork into a folder that is no project: %v", err)
	}
}

// A message that can't be sent is refused before anything is copied; one the
// agent refuses after that still answers the chat it was meant for.
func TestForkWhenTheMessageFails(t *testing.T) {
	svc, rec, _ := forkable(t)
	forks, copied := 0, rec.fork
	rec.fork = func(req agent.ForkRequest) (string, error) { forks++; return copied(req) }
	if _, err := svc.Fork(t.Context(), "claude:sess-1", "phone", chat.Turn{Prompt: " ", From: &chat.Caller{ChatID: "claude:sess-1"}}, chat.ForkTo{}); !errors.Is(err, errkind.ErrInvalid) || forks != 0 {
		t.Fatalf("empty message: %v, %d forks", err, forks)
	}
	rec.sendErr = errors.New("busy")
	f, err := svc.Fork(t.Context(), "claude:sess-1", "phone", chat.Turn{Prompt: "go"}, chat.ForkTo{})
	if err != nil || f.ChatID == "" || !errors.Is(f.SendErr, rec.sendErr) {
		t.Fatalf("refused message: %+v, %v", f, err)
	}
}

// A copy with no message waits with the chat's permission, or the one its device
// sends, whatever the reply it was cut at ran with. Reading its file again, as
// after a title is written to it, changes nothing.
func TestForkKeepsThePermission(t *testing.T) {
	svc, _, sync := forkable(t,
		`{"type":"user","uuid":"u2","promptId":"p2","sessionId":"sess-1","cwd":"/srv/demo","timestamp":"2026-01-01T00:01:00Z","permissionMode":"bypassPermissions","message":{"role":"user","content":"go on"}}`,
		`{"type":"user","uuid":"u3","promptId":"p3","sessionId":"sess-1","cwd":"/srv/demo","timestamp":"2026-01-01T00:02:00Z","permissionMode":"default","message":{"role":"user","content":"ask first"}}`)
	const ask, edits = agent.PermissionApprovalRequired, agent.PermissionAutoAcceptEdits
	for name, c := range map[string]struct {
		sent       agent.TurnConfig
		after      string
		permission agent.PermissionMode
		mode       string
	}{
		"the chat's own":            {permission: ask, mode: "agent"},
		"the chat's own, cut":       {after: "p2", permission: ask, mode: "agent"},
		"the device's, cut":         {sent: agent.TurnConfig{PermissionMode: edits, Mode: "plan"}, after: "p2", permission: edits, mode: "plan"},
		"the device's, out of plan": {sent: agent.TurnConfig{PermissionMode: edits}, permission: edits, mode: "agent"},
	} {
		f, err := svc.Fork(t.Context(), "claude:sess-1", "phone", chat.Turn{Config: c.sent}, chat.ForkTo{After: c.after})
		if err != nil {
			t.Fatal(name, err)
		}
		rows := 4 // three prompts and the fork's divider
		if c.after != "" {
			rows = 3
		}
		if page, err := svc.Messages(f.ChatID, chat.Page{Tail: true, Limit: 10}); err != nil || len(page.Events) != rows {
			t.Fatalf("%s: the copy has %+v, %v", name, page.Events, err)
		}
		for _, when := range []string{"made", "read again"} {
			if info, err := svc.Info(f.ChatID); err != nil || info.PermissionMode != string(c.permission) || info.Mode != c.mode {
				t.Errorf("%s: once %s it has %q in %q, want %q in %q (%v)", name, when, info.PermissionMode, info.Mode, c.permission, c.mode, err)
			}
			sync.Once(t.Context())
		}
	}
}

// A chat can't be deleted while a copy of it is being made.
func TestDeleteWaitsForAForkBeingMade(t *testing.T) {
	svc, rec, _ := forkable(t)
	copied := rec.fork
	var during error
	rec.fork = func(req agent.ForkRequest) (string, error) {
		during = svc.Delete("claude:sess-1")
		return copied(req)
	}
	if _, err := svc.Fork(t.Context(), "claude:sess-1", "phone", chat.Turn{}, chat.ForkTo{}); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(during, chatswitch.ErrBusy) {
		t.Fatalf("delete during the fork: %v", during)
	}
	if err := svc.Delete("claude:sess-1"); err != nil {
		t.Fatalf("delete after it: %v", err)
	}
}

// A pick that can't run is refused before anything is copied: a pick with no
// message to carry it, and a sender that can't switch.
func TestForkRefusesAPickItCannotRun(t *testing.T) {
	svc, rec, _ := forkable(t)
	forks, copied := 0, rec.fork
	rec.fork = func(req agent.ForkRequest) (string, error) { forks++; return copied(req) }
	if _, err := svc.Fork(t.Context(), "claude:sess-1", "phone", chat.Turn{}, chat.ForkTo{Agent: agent.KindCodex}); !errors.Is(err, errkind.ErrInvalid) || forks != 0 {
		t.Fatalf("pick without a message: %v, %d forks", err, forks)
	}
	turn := chat.Turn{Prompt: "go", Device: "phone"}
	if _, err := svc.Fork(t.Context(), "claude:sess-1", "phone", turn, chat.ForkTo{Agent: agent.KindCodex}); !errors.Is(err, errkind.ErrUnavailable) || forks != 0 {
		t.Fatalf("sender that can't switch: %v, %d forks", err, forks)
	}
	// The chat's own agent is no pick: the copy is made and sent into as usual.
	f, err := svc.Fork(t.Context(), "claude:sess-1", "phone", turn, chat.ForkTo{Agent: agent.KindClaude})
	if err != nil || f.SendErr != nil || forks != 1 || rec.last.Agent != agent.KindClaude || rec.last.SessionID != f.ChatID.SessionID() {
		t.Fatalf("same agent: %+v, %v, %d forks, sent %+v", f, err, forks, rec.last)
	}
}
