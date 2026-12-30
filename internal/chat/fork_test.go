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
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/host"
	"github.com/repogoapp/host/internal/testhost"
)

// forkable is a chat service over a real Claude transcript, claude:sess-1,
// forked by Claude's own provider.
func forkable(t *testing.T) (*chat.Service, *recorder) {
	t.Helper()
	var root string
	th := testhost.New(t, func(c *host.Config) { root = c.ProviderRoot })
	dir := filepath.Join(root, "claude", "projects", "-srv-demo")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	transcript := `{"type":"user","uuid":"u1","sessionId":"sess-1","cwd":"/srv/demo","timestamp":"2026-01-01T00:00:00Z","message":{"role":"user","content":"fix the login"}}` + "\n" +
		`{"type":"custom-title","customTitle":"Login","sessionId":"sess-1"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "sess-1.jsonl"), []byte(transcript), 0o600); err != nil {
		t.Fatal(err)
	}
	d := th.ChatDeps
	provider := claude.New(agent.Dependencies{Root: root})
	rec := &recorder{fork: func(req agent.ForkRequest) (string, error) { return provider.Fork(t.Context(), req) }}
	d.Sender = rec
	svc, err := chat.New(d)
	if err != nil {
		t.Fatal(err)
	}
	d.Sync.Once(t.Context())
	return svc, rec
}

func TestForkCopiesTheChatAndSendsIntoTheCopy(t *testing.T) {
	svc, rec := forkable(t)
	f, err := svc.Fork(t.Context(), "claude:sess-1", "phone", &chat.Turn{Prompt: "try it another way"}, "", "")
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
	again, err := svc.Fork(t.Context(), f.ChatID, "phone", nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := svc.Info(again.ChatID); c.Title != "Login (fork)" || again.Turn.TurnID != "" || rec.n != 1 {
		t.Fatalf("fork without a message: %+v titled %q, %d turns", again, c.Title, rec.n)
	}
}

// A message that can't be sent is refused before anything is copied; one the
// agent refuses after that still answers the chat it was meant for.
func TestForkWhenTheMessageFails(t *testing.T) {
	svc, rec := forkable(t)
	forks, copied := 0, rec.fork
	rec.fork = func(req agent.ForkRequest) (string, error) { forks++; return copied(req) }
	if _, err := svc.Fork(t.Context(), "claude:sess-1", "phone", &chat.Turn{Prompt: " "}, "", ""); !errors.Is(err, errkind.ErrInvalid) || forks != 0 {
		t.Fatalf("empty message: %v, %d forks", err, forks)
	}
	rec.sendErr = errors.New("busy")
	f, err := svc.Fork(t.Context(), "claude:sess-1", "phone", &chat.Turn{Prompt: "go"}, "", "")
	if err != nil || f.ChatID == "" || !errors.Is(f.SendErr, rec.sendErr) {
		t.Fatalf("refused message: %+v, %v", f, err)
	}
}

// A chat can't be deleted while a copy of it is being made.
func TestDeleteWaitsForAForkBeingMade(t *testing.T) {
	svc, rec := forkable(t)
	copied := rec.fork
	var during error
	rec.fork = func(req agent.ForkRequest) (string, error) {
		during = svc.Delete("claude:sess-1")
		return copied(req)
	}
	if _, err := svc.Fork(t.Context(), "claude:sess-1", "phone", nil, "", ""); err != nil {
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
	svc, rec := forkable(t)
	forks, copied := 0, rec.fork
	rec.fork = func(req agent.ForkRequest) (string, error) { forks++; return copied(req) }
	if _, err := svc.Fork(t.Context(), "claude:sess-1", "phone", nil, agent.KindCodex, ""); !errors.Is(err, errkind.ErrInvalid) || forks != 0 {
		t.Fatalf("pick without a message: %v, %d forks", err, forks)
	}
	turn := &chat.Turn{Prompt: "go", Device: "phone"}
	if _, err := svc.Fork(t.Context(), "claude:sess-1", "phone", turn, agent.KindCodex, ""); !errors.Is(err, errkind.ErrUnavailable) || forks != 0 {
		t.Fatalf("sender that can't switch: %v, %d forks", err, forks)
	}
	// The chat's own agent is no pick: the copy is made and sent into as usual.
	f, err := svc.Fork(t.Context(), "claude:sess-1", "phone", turn, agent.KindClaude, "")
	if err != nil || f.SendErr != nil || forks != 1 || rec.last.Agent != agent.KindClaude || rec.last.SessionID != f.ChatID.SessionID() {
		t.Fatalf("same agent: %+v, %v, %d forks, sent %+v", f, err, forks, rec.last)
	}
}
