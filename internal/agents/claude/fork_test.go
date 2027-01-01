package claude

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/errkind"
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

// A fork after a turn ends at that turn's last line, though replies don't name
// their turn, and a result it was still owed isn't in it.
func TestForkEndsAtATurn(t *testing.T) {
	p := New(agent.Dependencies{Root: t.TempDir()})
	dir := filepath.Join(p.home, "projects", "-srv-demo")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"user","promptId":"p1","sessionId":"old","cwd":"/srv/demo","message":{"role":"user","content":"one"}}`,
		`{"type":"assistant","sessionId":"old","message":{"role":"assistant","content":[{"type":"tool_use","id":"call","name":"Task","input":{}}]}}`,
		`{"type":"user","promptId":"p1","sessionId":"old","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call","content":"launched"}]}}`,
		`{"type":"assistant","sessionId":"old","message":{"role":"assistant","content":[{"type":"text","text":"done one"}]}}`,
		`{"type":"system","subtype":"turn_duration","sessionId":"old"}`,
		`{"type":"user","promptId":"p2","sessionId":"old","message":{"role":"user","content":"two"}}`,
		`{"type":"user","promptId":"p1","sessionId":"old","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"call","content":"finished"}]}}`,
		`{"type":"assistant","sessionId":"old","message":{"role":"assistant","content":[{"type":"text","text":"done two"}]}}`,
	}
	if err := os.WriteFile(filepath.Join(dir, "old.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for turn, kept := range map[string]int{"p1": 4, "p2": 8} {
		id, err := p.Fork(t.Context(), agent.ForkRequest{SessionID: "old", AfterTurn: turn})
		if err != nil {
			t.Fatal(err)
		}
		want := strings.ReplaceAll(strings.Join(lines[:kept], "\n")+"\n", `"old"`, `"`+id+`"`)
		if got, _ := os.ReadFile(filepath.Join(dir, id+".jsonl")); string(got) != want {
			t.Fatalf("after %s the copy is\n%s", turn, got)
		}
	}
	if _, err := p.Fork(t.Context(), agent.ForkRequest{SessionID: "old", AfterTurn: "gone"}); !errors.Is(err, session.ErrNotFound) {
		t.Fatalf("fork after a missing turn: %v", err)
	}
	if found, _ := filepath.Glob(filepath.Join(dir, "*")); len(found) != 3 {
		t.Fatalf("left %v", found)
	}
}

// A fork into another folder is listed there, and its later lines still say
// where their turns ran. The original stays where it was.
func TestForkIntoAnotherFolder(t *testing.T) {
	p := New(agent.Dependencies{Root: t.TempDir()})
	dir := filepath.Join(p.home, "projects", "-srv-demo")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"user","sessionId":"old","cwd":"/srv/demo","message":{"role":"user","content":"hi"}}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "old.jsonl"), []byte(line+line), 0o600); err != nil {
		t.Fatal(err)
	}
	id, err := p.Fork(t.Context(), agent.ForkRequest{SessionID: "old", Cwd: "/srv/demo.two", Moved: true})
	if err != nil {
		t.Fatal(err)
	}
	line = strings.ReplaceAll(line, `"old"`, `"`+id+`"`)
	want := strings.Replace(line, "/srv/demo", "/srv/demo.two", 1) + line
	if got, err := os.ReadFile(filepath.Join(p.home, "projects", "-srv-demo-two", id+".jsonl")); string(got) != want {
		t.Fatalf("copy is\n%s\n%v", got, err)
	}
	metas, err := p.sessions.List()
	if err != nil || len(metas) != 2 {
		t.Fatalf("List = %+v, %v", metas, err)
	}
	for _, m := range metas {
		if want := map[string]string{"old": "/srv/demo", id: "/srv/demo.two"}[m.ID]; m.Cwd != want {
			t.Errorf("%s runs in %q, want %q", m.ID, m.Cwd, want)
		}
	}
	if _, err := p.Fork(t.Context(), agent.ForkRequest{SessionID: "old", Cwd: "/" + strings.Repeat("a", 200), Moved: true}); !errors.Is(err, errkind.ErrUnavailable) {
		t.Errorf("fork into a folder Claude shortens: %v", err)
	}
}
