package codex

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/session"
)

func said(text string) string {
	return `{"timestamp":"2026-12-23T10:00:00Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + text + `"}]}}` + "\n"
}

// rollout writes a thread's file, forked from base at end when base is set.
func rollout(t *testing.T, home, id, base string, end int, body string) string {
	t.Helper()
	history := "null"
	if base != "" {
		history = fmt.Sprintf(`{"thread_id":%q,"end_byte_offset":%d}`, base, end)
	}
	text := fmt.Sprintf(`{"type":"session_meta","payload":{"session_id":%q,"id":%q,"cwd":"/srv/demo","history_base":%s}}`+"\n", id, id, history) + body
	dir := filepath.Join(home, "sessions", "2026", "12", "23")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rollout-2026-12-23T10-00-00-"+id+".jsonl"), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return text
}

// A fork reads its parents' messages up to where each was forked, never what
// they said after, and a parent can't be deleted from under it.
func TestForkReadsItsParentsHistory(t *testing.T) {
	home := t.TempDir()
	model := `{"timestamp":"2026-12-23T10:00:00Z","type":"turn_context","payload":{"model":"gpt-6","effort":"high"}}` + "\n"
	a := rollout(t, home, "a", "", 0, model+said("one"))
	rollout(t, home, "a", "", 0, model+said("one")+said("after a's fork"))
	b := rollout(t, home, "b", "a", len(a), said("two"))
	rollout(t, home, "b", "a", len(a), said("two")+said("after b's fork"))
	rollout(t, home, "c", "b", len(b), "")
	rollout(t, home, "lost", "gone", 10, said("alone"))

	sessions := NewSessions(home)
	metas, err := sessions.List()
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]session.Meta{}
	for _, m := range metas {
		byID[m.ID] = m
	}
	for id, want := range map[string]string{
		"a": "one,after a's fork", "b": "one,two,after b's fork", "c": "one,two", "lost": "alone",
	} {
		events, err := session.ReadAll(byID[id], sessions)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for i, e := range events {
			got = append(got, e.Text)
			if e.SessionID != id || e.Seq != uint64(i+1) {
				t.Errorf("%s row %d is %s #%d", id, i, e.SessionID, e.Seq)
			}
		}
		if strings.Join(got, ",") != want {
			t.Errorf("%s reads %q, want %q", id, got, want)
		}
	}
	if c := byID["c"]; c.Model != "gpt-6" || c.Settings.ReasoningLevel != "high" {
		t.Errorf("a fork with no turn runs on %+v", c)
	}
	if err := sessions.Delete(byID["a"]); !errors.Is(err, errkind.ErrInvalid) {
		t.Fatalf("delete of a forked thread: %v", err)
	}
	if err := sessions.Delete(byID["c"]); err != nil {
		t.Fatal(err)
	}
	if err := sessions.Delete(byID["b"]); err != nil {
		t.Fatalf("delete once its fork is gone: %v", err)
	}
}

// A fork of a thread in Codex's older format copies its parent's lines, the
// parent's session_meta among them.
func TestForkOfAnOlderThreadKeepsItsOwnID(t *testing.T) {
	home := t.TempDir()
	parent := rollout(t, home, "old", "", 0, said("one"))
	rollout(t, home, "fork", "", 0, parent)
	metas, err := NewSessions(home).List()
	if err != nil || len(metas) != 2 {
		t.Fatalf("List = %+v, %v", metas, err)
	}
}

// A fork stays open for its first message, on either kind of app server.
func TestForkOpensTheThreadItsFirstMessageRunsOn(t *testing.T) {
	shared, _ := sharedRunner(t)
	for name, r := range map[string]*runner{"own": testRunner(t), "background": shared} {
		cwd := t.TempDir()
		id, err := r.Fork(t.Context(), agent.ForkRequest{SessionID: "thread-old", Cwd: cwd})
		if err != nil || id != "fork-of-thread-old" {
			t.Fatalf("%s: fork %q: %v", name, id, err)
		}
		key := agent.ChatID(agent.KindCodex, id)
		opened, ok := r.pool.Get(key)
		if !ok {
			t.Fatalf("%s: the fork isn't open", name)
		}
		r.pool.Release(key, opened)
		result, text, _, err := turnOf(t, r, agent.TurnRequest{ChatID: key, SessionID: id, Cwd: cwd, Prompt: "hello"}, nil)
		if err != nil || text != "hello" || result.SessionID != id {
			t.Fatalf("%s: turn %+v said %q: %v", name, result, text, err)
		}
		after, _ := r.pool.Get(key)
		r.pool.Release(key, after)
		if after != opened {
			t.Errorf("%s: the first message reopened the thread", name)
		}
		if id, err := r.Fork(t.Context(), agent.ForkRequest{SessionID: "thread-old", Cwd: cwd, AfterTurn: "turn-1"}); err != nil || id != "fork-of-thread-old-after-turn-1" {
			t.Errorf("%s: fork after a turn %q: %v", name, id, err)
		}
		if _, err := r.Fork(t.Context(), agent.ForkRequest{SessionID: "missing", Cwd: cwd}); err == nil {
			t.Errorf("%s: forked a thread Codex doesn't have", name)
		}
	}
}
