package acp

import (
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/errkind"
)

// A fork is a chat of its own with the turns so far, on the session the agent
// copied: its messages and the original's stay apart.
func TestForkContinuesOnItsOwn(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root, "REPOGO_FAKE_ACP_FORK=1", "REPOGO_FAKE_ACP_LOAD=1")
	first := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "hello"}, allowAll)
	if first.err != nil {
		t.Fatal(first.err)
	}
	before := kinds(history(t, p, first.chat))
	id, err := p.Fork(t.Context(), agent.ForkRequest{SessionID: first.chat, Cwd: dir})
	if err != nil {
		t.Fatal(err)
	}
	if got := kinds(history(t, p, id)); !slices.Equal(got, before) {
		t.Fatalf("fork reads %q, want %q", got, before)
	}
	// A replayed conversation would lead the prompt, so the fake would echo it.
	if got := send(t, p, agent.TurnRequest{Cwd: dir, SessionID: id, Prompt: "session"}, allowAll); got.err != nil || got.text != "fork-of-s1" {
		t.Fatalf("the fork ran on %q: %v", got.text, got.err)
	}
	if got := kinds(history(t, p, first.chat)); !slices.Equal(got, before) {
		t.Fatalf("the original now reads %q", got)
	}
	// A restarted host reopens the fork's session, not the original's.
	later := provider(t, root, "REPOGO_FAKE_ACP_FORK=1", "REPOGO_FAKE_ACP_LOAD=1")
	if got := send(t, later, agent.TurnRequest{Cwd: dir, SessionID: id, Prompt: "session"}, allowAll); got.err != nil || got.text != "fork-of-s1" {
		t.Fatalf("after a restart the fork ran on %q: %v", got.text, got.err)
	}
}

// A chat the agent began on its own is forked with the turns in its record.
func TestForkOfAnAdoptedChatReadsTheAgentsRecord(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root, "REPOGO_FAKE_ACP_FORK=1")
	p.cfg.Adopt = func(string) (string, bool) { return dir, true }
	p.cfg.Past = func(string) ([]agent.Event, error) {
		return []agent.Event{{Kind: agent.EventUserMessage, TurnID: "t", Text: "from the terminal", At: 1000}}, nil
	}
	id, err := p.Fork(t.Context(), agent.ForkRequest{SessionID: "native", Cwd: dir})
	if err != nil {
		t.Fatal(err)
	}
	events := history(t, p, id)
	if len(events) != 1 || events[0].Text != "from the terminal" || events[0].At != 1000 {
		t.Fatalf("fork reads %+v", events)
	}
	if link := p.sessions.Links()["fork-of-native"]; link.Chat != id {
		t.Fatalf("the agent's session belongs to %q", link.Chat)
	}
}

func TestForkIsRefusedByAnAgentWithoutIt(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root)
	first := send(t, p, agent.TurnRequest{Cwd: dir, Prompt: "hello"}, allowAll)
	if _, err := p.Fork(t.Context(), agent.ForkRequest{SessionID: first.chat, Cwd: dir}); !errors.Is(err, errkind.ErrUnavailable) {
		t.Fatalf("fork: %v", err)
	}
	if files, _ := os.ReadDir(p.sessions.dir); len(files) != 1 {
		t.Fatalf("a refused fork left %d chats", len(files))
	}
}

// A process works in one folder, so a copy can't move to another.
func TestForkIntoAnotherFolderIsRefused(t *testing.T) {
	dir, root := project(t)
	p := provider(t, root, "REPOGO_FAKE_ACP_FORK=1")
	if _, err := p.Fork(t.Context(), agent.ForkRequest{SessionID: "any", Cwd: dir, Moved: true}); !errors.Is(err, errkind.ErrUnavailable) {
		t.Fatalf("fork: %v", err)
	}
}
