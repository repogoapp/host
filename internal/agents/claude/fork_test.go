package claude

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/session"
)

// A fork is the transcript under its own id, without the line the CLI is
// still writing, and with the subagents its calls started.
func TestForkCopiesTheTranscriptUnderANewID(t *testing.T) {
	p := New(agent.Dependencies{Root: t.TempDir()})
	dir := filepath.Join(p.home, "projects", "-srv-demo")
	agents := filepath.Join(dir, "old", "subagents")
	if err := os.MkdirAll(agents, 0o700); err != nil {
		t.Fatal(err)
	}
	lines := `{"type":"user","uuid":"u1","sessionId":"old","cwd":"/srv/demo","message":{"role":"user","content":"say \"sessionId\":\"old\""}}` + "\n" +
		`{"type":"assistant","uuid":"a1","sessionId":"old","message":{"role":"assistant","content":[{"type":"text","text":"ok"}]}}` + "\n"
	original := lines + `{"type":"assistant","sessionId":"old","mess`
	from := filepath.Join(dir, "old.jsonl")
	for path, text := range map[string]string{
		from: original, filepath.Join(agents, "agent-1.meta.json"): `{"agentType":"Explore","toolUseId":"call"}`,
		filepath.Join(agents, "agent-1.jsonl"): "{}\n",
	} {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	id, err := p.Fork(t.Context(), agent.ForkRequest{SessionID: "old"})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"type":"user","uuid":"u1","sessionId":"` + id + `","cwd":"/srv/demo","message":{"role":"user","content":"say \"sessionId\":\"old\""}}` + "\n" +
		`{"type":"assistant","uuid":"a1","sessionId":"` + id + `","message":{"role":"assistant","content":[{"type":"text","text":"ok"}]}}` + "\n"
	if got, _ := os.ReadFile(filepath.Join(dir, id+".jsonl")); string(got) != want {
		t.Fatalf("copy is\n%s", got)
	}
	if got, _ := os.ReadFile(from); string(got) != original {
		t.Fatal("the original changed")
	}
	metas, err := p.sessions.List()
	if err != nil || len(metas) != 2 {
		t.Fatalf("List = %+v, %v", metas, err)
	}
	for _, m := range metas {
		if kids, _ := p.sessions.Children(m); len(kids) != 1 || kids[0].CallID != "call" {
			t.Fatalf("%s has subagents %+v", m.ID, kids)
		}
	}
	if _, err := p.Fork(t.Context(), agent.ForkRequest{SessionID: "gone"}); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("fork of a missing session: %v", err)
	}
}
