package chat_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chat"
	"github.com/repogoapp/host/internal/git"
	"github.com/repogoapp/host/internal/testhost"
)

// namer is a recorder whose agent names chats with answer.
type namer struct {
	recorder
	answer func(ctx context.Context) (string, error)
}

func (n *namer) AnswerOnce(ctx context.Context, _ agent.Kind, _, _ string) (string, error) {
	return n.answer(ctx)
}

func named(title string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) { return title, nil }
}

// worktreeService is a chat service whose project is a repository with one commit.
func worktreeService(t *testing.T, answer func(context.Context) (string, error)) (*chat.Service, *namer, *testhost.Host) {
	t.Helper()
	h := testhost.New(t)
	gitIn(t, h.Root, "init", "-q", "-b", "main")
	gitIn(t, h.Root, "add", ".")
	gitIn(t, h.Root, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "first")
	d := h.ChatDeps
	rec := &namer{answer: answer}
	d.Sender, d.Transcripts = rec, &transcripts{}
	svc, err := chat.New(d)
	if err != nil {
		t.Fatal(err)
	}
	return svc, rec, h
}

func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func startIn(h *testhost.Host, worktree git.WorktreeStart) chat.Start {
	return chat.Start{Path: h.Root, Agent: string(agent.KindClaude), Worktree: git.WorktreeFrom{Start: worktree}}
}

// Without a title the branch and folder are two random words, made without
// waiting for the agent: the chat is queued untitled, for it to name later. The
// agent runs there, and the folder is a project like any other.
func TestStartInAWorktree(t *testing.T) {
	svc, rec, h := worktreeService(t, func(ctx context.Context) (string, error) {
		<-ctx.Done()
		return "", ctx.Err()
	})
	started, err := svc.Start(t.Context(), startIn(h, git.StartLocal), chat.Turn{Prompt: "why does login flash"})
	if err != nil {
		t.Fatal(err)
	}
	dir, name := filepath.Split(started.Cwd)
	if filepath.Clean(dir) != filepath.Join(h.ChatDeps.WorktreesDir, "project") || !twoWords.MatchString(name) {
		t.Fatalf("started in %q, want two words in the worktrees folder", started.Cwd)
	}
	if rec.last.Cwd != started.Cwd || rec.last.Title != "" {
		t.Fatalf("queued in %q as %q, want %q untitled", rec.last.Cwd, rec.last.Title, started.Cwd)
	}
	if branch := gitIn(t, started.Cwd, "branch", "--show-current"); branch != name {
		t.Fatalf("branch %q, want %q", branch, name)
	}
	if got, err := h.ChatDeps.Files.Contain(started.Cwd); err != nil || got != started.Cwd {
		t.Fatalf("the worktree isn't a project: %q, %v", got, err)
	}
}

var twoWords = regexp.MustCompile(`^[a-z]+-[a-z]+$`)

// A given title names the chat, its branch and its folder.
func TestStartInAWorktreeKeepsAGivenTitle(t *testing.T) {
	svc, rec, h := worktreeService(t, named("Something Else"))
	where := startIn(h, git.StartLocal)
	where.Title = "Nightly Review"
	started, err := svc.Start(t.Context(), where, chat.Turn{Prompt: "review this"})
	if err != nil || filepath.Base(started.Cwd) != "nightly-review" || rec.last.Title != "Nightly Review" {
		t.Fatalf("started %+v, %v; title %q", started, err, rec.last.Title)
	}
}

// A worktree that can't be made starts nothing, least of all in the project folder.
func TestStartInAWorktreeFailsRatherThanFallBack(t *testing.T) {
	svc, rec, h := worktreeService(t, named("Fix Login"))
	if err := os.RemoveAll(filepath.Join(h.Root, ".git")); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Start(t.Context(), startIn(h, git.StartLocal), chat.Turn{Prompt: "fix the login"}); err == nil || rec.n != 0 {
		t.Fatalf("outside git: %v, %d turns queued", err, rec.n)
	}
}

// A turn the agent manager refuses leaves no worktree or branch behind.
func TestARefusedStartRemovesItsWorktree(t *testing.T) {
	svc, rec, h := worktreeService(t, named("Fix Login"))
	refused := errors.New("no such agent")
	rec.sendErr = refused
	if _, err := svc.Start(t.Context(), startIn(h, git.StartLocal), chat.Turn{Prompt: "fix the login"}); !errors.Is(err, refused) {
		t.Fatalf("err %v, want the manager's", err)
	}
	if left, _ := filepath.Glob(filepath.Join(h.ChatDeps.WorktreesDir, "*", "*")); len(left) != 0 {
		t.Fatalf("left %v", left)
	}
	if branches := gitIn(t, h.Root, "branch", "--format=%(refname:short)"); branches != "main" {
		t.Fatalf("branches %q, want only main", branches)
	}
	if list := gitIn(t, h.Root, "worktree", "list"); strings.Contains(list, "\n") {
		t.Fatalf("git still records %q", list)
	}
}

// Without the option a start in a repository runs in its folder and makes nothing.
func TestStartWithoutAWorktreeMakesNone(t *testing.T) {
	svc, rec, h := worktreeService(t, func(context.Context) (string, error) { return "", agent.ErrNotFound })
	where := startIn(h, "")
	where.Title = "Fix Login"
	started, err := svc.Start(t.Context(), where, chat.Turn{Prompt: "fix the login"})
	if err != nil || started.Cwd != h.Root || rec.last.Cwd != h.Root {
		t.Fatalf("started %+v, %v; queued in %q", started, err, rec.last.Cwd)
	}
	if _, err := os.Stat(h.ChatDeps.WorktreesDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the worktrees folder: %v, want none", err)
	}
}
