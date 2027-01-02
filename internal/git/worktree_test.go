package git_test

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/files"
	"github.com/repogoapp/host/internal/git"
)

// worktreeRepo is a repo, an empty folder for its worktrees and a Trash. A
// worktree is a root once made, as the project list has it.
func worktreeRepo(t *testing.T) (svc *git.Service, dir, into, trash string) {
	t.Helper()
	_, dir = repo(t)
	base := filepath.Dir(dir)
	into, trash = filepath.Join(base, "worktrees"), filepath.Join(base, "trash")
	return git.New(files.New(files.Config{Roots: worktreeRoots{dir, into}, Trash: trash})), dir, into, trash
}

type worktreeRoots struct{ repo, into string }

func (r worktreeRoots) Roots() ([]string, error) {
	made, err := filepath.Glob(filepath.Join(r.into, "*", "*"))
	return append(made, r.repo), err
}

func create(t *testing.T, svc *git.Service, path, name, into string) git.Worktree {
	t.Helper()
	made, err := svc.CreateWorktree(t.Context(), path, name, into, git.WorktreeFrom{Start: git.StartLocal})
	if err != nil {
		t.Fatalf("create %q: %v", name, err)
	}
	return made
}

func output(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func read(t *testing.T, parts ...string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(parts...))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestCreateWorktreeStartsFromTheLatestCommitOnItsOwnBranch(t *testing.T) {
	svc, dir, into, _ := worktreeRepo(t)
	write(t, dir, "README.md", "unsaved\n")

	made := create(t, svc, dir, "Enlarge iPhone Send Button", into)

	if want := filepath.Join(into, "project", "enlarge-iphone-send-button"); made.Cwd != want {
		t.Errorf("cwd %s, want %s", made.Cwd, want)
	}
	if made.Branch != "enlarge-iphone-send-button" || output(t, made.Cwd, "branch", "--show-current") != made.Branch {
		t.Errorf("branch %q, checked out %q", made.Branch, output(t, made.Cwd, "branch", "--show-current"))
	}
	if head := revParse(t, dir, "HEAD"); made.Commit != head || revParse(t, made.Cwd, "HEAD") != head {
		t.Errorf("commit %s, want %s", made.Commit, head)
	}
	if got := read(t, made.Cwd, "README.md"); got != "hello\n" {
		t.Errorf("the worktree has uncommitted work: %q", got)
	}
	if got := read(t, dir, "README.md"); got != "unsaved\n" {
		t.Errorf("the original lost its uncommitted work: %q", got)
	}
	if got := output(t, dir, "branch", "--show-current"); got != "main" {
		t.Errorf("the original moved to %s", got)
	}
}

func TestCreateWorktreeNames(t *testing.T) {
	svc, dir, into, _ := worktreeRepo(t)
	for _, c := range []struct{ title, want string }{
		{"Fix: the login / signup flash!", "fix-the-login-signup-flash"},
		{"--force ../../etc", "force-etc"},
		{"ログイン 修正", "ログイン-修正"},
		{"🚀", "worktree"},
		{"", "worktree-2"},
		{"One two three four five six seven eight nine ten eleven", "one-two-three-four-five-six-seven-eight-nine-ten"},
		{strings.Repeat("x", 80), strings.Repeat("x", 50)},
	} {
		if made := create(t, svc, dir, c.title, into); made.Branch != c.want || filepath.Base(made.Cwd) != c.want {
			t.Errorf("%q: branch %q in %s, want %q", c.title, made.Branch, made.Cwd, c.want)
		}
	}
}

// The placeholder is read from the folder, so renaming the branch keeps it. A
// named worktree and the project itself have none.
func TestPlaceholderBranch(t *testing.T) {
	svc, dir, into, _ := worktreeRepo(t)
	random := git.RandomName()
	for _, want := range []string{random, random + "-2"} {
		made := create(t, svc, dir, random, into)
		gitCmd(t, made.Cwd, "branch", "-m", "fix/"+want)
		below := filepath.Join(made.Cwd, "below")
		if err := os.MkdirAll(below, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, at := range []string{made.Cwd, below} {
			if got := git.PlaceholderBranch(at); got != want {
				t.Errorf("%s: got %q, want %q", at, got, want)
			}
		}
	}
	for _, title := range []string{"Nightly Review", "Blue Login", "Blue Otter Fix"} {
		if got := git.PlaceholderBranch(create(t, svc, dir, title, into).Cwd); got != "" {
			t.Errorf("%s: got %q, want none", title, got)
		}
	}
	for _, at := range []string{dir, t.TempDir()} {
		if got := git.PlaceholderBranch(at); got != "" {
			t.Errorf("%s: got %q, want none", at, got)
		}
	}
}

func TestCreateWorktreeNumbersANameInUse(t *testing.T) {
	svc, dir, into, _ := worktreeRepo(t)
	gitCmd(t, dir, "branch", "Local")
	gitCmd(t, dir, "branch", "nested/branch")
	gitCmd(t, dir, "update-ref", "refs/remotes/origin/remote", "HEAD")
	kept := filepath.Join(into, "project", "folder")
	if err := os.MkdirAll(kept, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, kept, "mine.txt", "mine\n")

	for _, name := range []string{"local", "nested", "remote", "folder"} {
		if made := create(t, svc, dir, name, into); made.Branch != name+"-2" || filepath.Base(made.Cwd) != name+"-2" {
			t.Errorf("%s: got %s in %s", name, made.Branch, made.Cwd)
		}
	}
	if made := create(t, svc, dir, "local", into); made.Branch != "local-3" {
		t.Errorf("a third: got %s", made.Branch)
	}
	if got := read(t, kept, "mine.txt"); got != "mine\n" {
		t.Errorf("a folder already there changed: %q", got)
	}
}

func TestCreateWorktreeFromAFolderInsideTheRepository(t *testing.T) {
	svc, dir, into, _ := worktreeRepo(t)
	app := filepath.Join(dir, "apps", "web")
	if err := os.MkdirAll(app, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, app, "index.ts", "web\n")
	if _, err := svc.CreateWorktree(t.Context(), app, "early", into, git.WorktreeFrom{Start: git.StartLocal}); !errors.Is(err, git.ErrInvalidMutation) {
		t.Fatalf("a folder no commit has: %v", err)
	}
	commit(t, dir, "web")

	made := create(t, svc, app, "web", into)
	if want := filepath.Join(into, "project", "web", "apps", "web"); made.Cwd != want {
		t.Fatalf("cwd %s, want %s", made.Cwd, want)
	}
	if got := read(t, made.Cwd, "index.ts"); got != "web\n" {
		t.Errorf("index.ts = %q", got)
	}
	// Deleting takes any folder in it, and takes the whole worktree.
	if err := svc.DeleteWorktree(t.Context(), made.Cwd, false); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(into, "project", "web")) {
		t.Error("only part of the worktree went")
	}
}

func TestCreateWorktreeFromAWorktreeKeepsTheRepositorysName(t *testing.T) {
	svc, dir, into, _ := worktreeRepo(t)
	first := create(t, svc, dir, "first", into)
	write(t, first.Cwd, "first.txt", "first\n")
	commit(t, first.Cwd, "first")

	second := create(t, svc, first.Cwd, "second", into)
	if want := filepath.Join(into, "project", "second"); second.Cwd != want {
		t.Errorf("cwd %s, want %s", second.Cwd, want)
	}
	if got := read(t, second.Cwd, "first.txt"); got != "first\n" {
		t.Errorf("it didn't start from the first worktree's commit: %q", got)
	}
}

func TestCreateWorktreeRefusals(t *testing.T) {
	svc, dir, into, _ := worktreeRepo(t)
	if _, err := svc.CreateWorktree(t.Context(), filepath.Dir(dir), "out", into, git.WorktreeFrom{Start: git.StartLocal}); !errors.Is(err, files.ErrOutsideRoots) {
		t.Errorf("outside every project: %v", err)
	}

	empty := filepath.Join(t.TempDir(), "empty")
	initRepo(t, empty)
	plain := t.TempDir()
	svc = git.New(files.New(files.Config{Roots: files.StaticRoots{empty, plain}}))
	if _, err := svc.CreateWorktree(t.Context(), empty, "none", into, git.WorktreeFrom{Start: git.StartLocal}); err == nil || !strings.Contains(err.Error(), "first commit") {
		t.Errorf("no commits: %v", err)
	}
	if _, err := svc.CreateWorktree(t.Context(), plain, "none", into, git.WorktreeFrom{Start: git.StartLocal}); err == nil {
		t.Error("a plain folder got a worktree")
	}
	if exists(into) {
		t.Error("a refusal left the worktrees folder behind")
	}
}

// The recorded submodule commit is only on this computer, and its remote is
// gone: the copy must come from the submodule that is already here.
func submoduleRepo(t *testing.T) (svc *git.Service, dir, into, origin string) {
	t.Helper()
	svc, dir, into, _ = worktreeRepo(t)
	origin = filepath.Join(filepath.Dir(dir), "library")
	initRepo(t, origin)
	write(t, origin, "lib.txt", "one\n")
	commit(t, origin, "lib")
	gitCmd(t, dir, "-c", "protocol.file.allow=always", "submodule", "add", "--name", "core lib", origin, "libs/my lib")
	sub := filepath.Join(dir, "libs", "my lib")
	for _, args := range [][]string{{"user.email", "test@example.com"}, {"user.name", "Test"}, {"commit.gpgsign", "false"}} {
		gitCmd(t, sub, "config", args[0], args[1])
	}
	write(t, sub, "lib.txt", "not pushed\n")
	commit(t, sub, "not pushed")
	commit(t, dir, "submodule")
	if err := os.RemoveAll(origin); err != nil {
		t.Fatal(err)
	}
	return svc, dir, into, origin
}

func TestCreateWorktreeCopiesSubmodules(t *testing.T) {
	svc, dir, into, origin := submoduleRepo(t)
	made := create(t, svc, dir, "with lib", into)

	sub, copied := filepath.Join(dir, "libs", "my lib"), filepath.Join(made.Cwd, "libs", "my lib")
	if got := read(t, copied, "lib.txt"); got != "not pushed\n" {
		t.Errorf("lib.txt = %q", got)
	}
	if got := output(t, copied, "remote", "get-url", "origin"); got != origin {
		t.Errorf("the copy pushes to %s, want %s", got, origin)
	}
	if got := output(t, made.Cwd, "status", "--porcelain"); got != "" {
		t.Errorf("a new worktree has changes: %s", got)
	}
	// What an agent may well run, which must leave the original working.
	gitCmd(t, made.Cwd, "submodule", "update", "--init")
	if got := output(t, sub, "status", "--porcelain"); got != "" {
		t.Errorf("the original submodule changed: %s", got)
	}
}

func TestCreateWorktreeCopiesNestedSubmodules(t *testing.T) {
	svc, dir, into, _ := submoduleRepo(t)
	sub := filepath.Join(dir, "libs", "my lib")
	inner := filepath.Join(filepath.Dir(dir), "inner")
	initRepo(t, inner)
	write(t, inner, "inner.txt", "inner\n")
	commit(t, inner, "inner")
	gitCmd(t, sub, "-c", "protocol.file.allow=always", "submodule", "add", inner, "inner")
	commit(t, sub, "inner")
	commit(t, dir, "inner")

	made := create(t, svc, dir, "nested", into)
	if got := read(t, made.Cwd, "libs", "my lib", "inner", "inner.txt"); got != "inner\n" {
		t.Errorf("inner.txt = %q", got)
	}
}

func TestCreateWorktreeLeavesOutASubmoduleNotCheckedOut(t *testing.T) {
	svc, dir, into, _ := submoduleRepo(t)
	gitCmd(t, dir, "submodule", "deinit", "--force", "--all")
	made := create(t, svc, dir, "without", into)
	if exists(filepath.Join(made.Cwd, "libs", "my lib", "lib.txt")) {
		t.Error("a submodule the project hasn't checked out was filled in")
	}
}

func TestCreateWorktreeUndoesAFailure(t *testing.T) {
	svc, dir, into, _ := submoduleRepo(t)
	kept := create(t, svc, dir, "kept", into)
	// The project records a submodule commit that nothing here has.
	gitCmd(t, dir, "update-index", "--cacheinfo", "160000,"+strings.Repeat("1", 40)+",libs/my lib")
	gitCmd(t, dir, "commit", "-m", "missing")

	if _, err := svc.CreateWorktree(t.Context(), dir, "broken", into, git.WorktreeFrom{Start: git.StartLocal}); err == nil || !strings.Contains(err.Error(), "libs/my lib") {
		t.Fatalf("want an error naming the submodule, got %v", err)
	}
	if exists(filepath.Join(into, "project", "broken")) {
		t.Error("the folder was left behind")
	}
	if got := output(t, dir, "branch", "--list", "broken"); got != "" {
		t.Errorf("the branch was left behind: %s", got)
	}
	if got := output(t, dir, "worktree", "list"); strings.Contains(got, "broken") || !strings.Contains(got, "kept") {
		t.Errorf("worktrees after undoing: %s", got)
	}
	if !exists(filepath.Join(kept.Cwd, "README.md")) {
		t.Error("undoing took another worktree")
	}
}

func TestDeleteWorktreeTrashesTheFolderAndKeepsTheBranch(t *testing.T) {
	svc, dir, into, trash := worktreeRepo(t)
	made := create(t, svc, dir, "done", into)
	write(t, made.Cwd, "work.txt", "work\n")
	commit(t, made.Cwd, "work")
	head := revParse(t, made.Cwd, "HEAD")

	if err := svc.DeleteWorktree(t.Context(), made.Cwd, false); err != nil {
		t.Fatal(err)
	}
	if exists(made.Cwd) {
		t.Error("the folder is still there")
	}
	trashed, _ := filepath.Glob(filepath.Join(trash, "done *"))
	if len(trashed) != 1 || read(t, trashed[0], "work.txt") != "work\n" {
		t.Fatalf("in the Trash: %v", trashed)
	}
	if got := revParse(t, dir, "done"); got != head {
		t.Errorf("the branch is at %s, want %s", got, head)
	}

	// The name stays taken, so what's in the Trash can be put back.
	if again := create(t, svc, dir, "done", into); again.Branch != "done-2" {
		t.Errorf("the name was reused: %s", again.Branch)
	}
	if err := os.Rename(trashed[0], made.Cwd); err != nil {
		t.Fatal(err)
	}
	if got := output(t, made.Cwd, "status", "--porcelain", "--branch"); got != "## done" {
		t.Errorf("put back, status = %q", got)
	}
}

func TestDeleteWorktreeAsksBeforeLosingUncommittedChanges(t *testing.T) {
	svc, dir, into, _ := submoduleRepo(t)
	for _, c := range []struct{ name, folder, file string }{
		{"edited", ".", "README.md"},
		{"new file", ".", "new.txt"},
		{"in a submodule", "libs/my lib", "new.txt"},
	} {
		made := create(t, svc, dir, c.name, into)
		write(t, filepath.Join(made.Cwd, c.folder), c.file, "unsaved\n")
		if err := svc.DeleteWorktree(t.Context(), made.Cwd, false); !errors.Is(err, git.ErrUnsavedFiles) {
			t.Errorf("%s: %v, want ErrUnsavedFiles", c.name, err)
		}
		if got := read(t, made.Cwd, c.folder, c.file); got != "unsaved\n" {
			t.Errorf("%s: a refusal changed the file: %q", c.name, got)
		}
		if err := svc.DeleteWorktree(t.Context(), made.Cwd, true); err != nil || exists(made.Cwd) {
			t.Errorf("%s: discarding: %v, still there %v", c.name, err, exists(made.Cwd))
		}
	}
}

func TestDeleteWorktreeRefusesWhatIsNotOne(t *testing.T) {
	svc, dir, into, _ := submoduleRepo(t)
	made := create(t, svc, dir, "stays", into)
	outside := filepath.Join(t.TempDir(), "outside")
	gitCmd(t, dir, "worktree", "add", "-b", "outside", outside)

	for name, path := range map[string]string{
		"the main checkout":        dir,
		"a submodule":              filepath.Join(dir, "libs", "my lib"),
		"a worktree's submodule":   filepath.Join(made.Cwd, "libs", "my lib"),
		"one that's not a project": outside,
	} {
		if err := svc.DeleteWorktree(t.Context(), path, true); err == nil {
			t.Errorf("%s was deleted", name)
		}
		if !exists(path) {
			t.Errorf("%s is gone", name)
		}
	}
}

func TestCreateWorktreeAtOnceGivesEachItsOwn(t *testing.T) {
	svc, dir, into, _ := worktreeRepo(t)
	const count = 5
	branches, errs := make(chan string, count), make(chan error, count)
	for range count {
		go func() {
			made, err := svc.CreateWorktree(t.Context(), dir, "same", into, git.WorktreeFrom{Start: git.StartLocal})
			branches <- made.Branch
			errs <- err
		}()
	}
	var got []string
	for range count {
		if err := <-errs; err != nil {
			t.Error(err)
		}
		got = append(got, <-branches)
	}
	slices.Sort(got)
	if want := []string{"same", "same-2", "same-3", "same-4", "same-5"}; !slices.Equal(got, want) {
		t.Errorf("branches %v, want %v", got, want)
	}
}

func TestWorktreeIncludesLocalChangesWithoutTouchingSource(t *testing.T) {
	svc, dir, into, _ := worktreeRepo(t)
	write(t, dir, ".gitignore", "ignored\n")
	write(t, dir, "remove", "gone")
	commit(t, dir, "base")
	write(t, dir, "README.md", "staged\n")
	run(t, dir, "add", "README.md")
	write(t, dir, "README.md", "working\n")
	write(t, dir, "new file", "a\x00b")
	write(t, dir, "ignored", "skip")
	if err := os.Remove(filepath.Join(dir, "remove")); err != nil {
		t.Fatal(err)
	}
	before := output(t, dir, "status", "--porcelain")
	made, err := svc.CreateWorktree(t.Context(), dir, "copy", into, git.WorktreeFrom{Start: git.StartLocal, IncludeChanges: true})
	if err != nil {
		t.Fatal(err)
	}
	if read(t, made.Cwd, "README.md") != "working\n" || read(t, made.Cwd, "new file") != "a\x00b" ||
		exists(filepath.Join(made.Cwd, "ignored")) || exists(filepath.Join(made.Cwd, "remove")) {
		t.Fatal("wrong working files in copy")
	}
	if output(t, dir, "status", "--porcelain") != before || output(t, dir, "show", ":README.md") != "staged" ||
		read(t, dir, "README.md") != "working\n" || read(t, dir, "new file") != "a\x00b" {
		t.Fatal("source index or files changed")
	}
}

func TestWorktreeConflictRollsBackOnlyTheCopy(t *testing.T) {
	svc, dir, into, _ := worktreeRepo(t)
	// The remote's copy has moved on in the file that's being edited.
	branch := output(t, dir, "branch", "--show-current")
	first := output(t, dir, "rev-parse", "HEAD")
	write(t, dir, "README.md", "theirs\n")
	commit(t, dir, "theirs")
	origin := filepath.Join(filepath.Dir(dir), "origin.git")
	gitCmd(t, dir, "init", "--bare", origin)
	gitCmd(t, dir, "remote", "add", "origin", origin)
	gitCmd(t, dir, "push", "origin", branch)
	gitCmd(t, dir, "reset", "--hard", first)
	write(t, dir, "README.md", "working\n")
	_, err := svc.CreateWorktree(t.Context(), dir, "copy", into, git.WorktreeFrom{
		Start: git.StartAuto, Branch: branch, IncludeChanges: true,
	})
	if !errors.Is(err, errkind.ErrInvalid) || !strings.Contains(err.Error(), "Include Uncommitted Changes") {
		t.Fatalf("want actionable conflict, got %v", err)
	}
	if exists(filepath.Join(into, "project", "copy")) || output(t, dir, "branch", "--list", "copy") != "" ||
		read(t, dir, "README.md") != "working\n" {
		t.Fatal("failed copy was left behind or source changed")
	}
}

func TestWorktreeChangesGoOnlyWithTheFoldersBranch(t *testing.T) {
	svc, dir, into, _ := worktreeRepo(t)
	gitCmd(t, dir, "branch", "other")
	write(t, dir, "README.md", "working\n")
	from := git.WorktreeFrom{Start: git.StartLocal, Branch: "other", IncludeChanges: true}
	if _, err := svc.CreateWorktree(t.Context(), dir, "copy", into, from); !errors.Is(err, errkind.ErrInvalid) {
		t.Fatalf("want another branch refused, got %v", err)
	}
	from.Branch = output(t, dir, "branch", "--show-current")
	made, err := svc.CreateWorktree(t.Context(), dir, "copy", into, from)
	if err != nil {
		t.Fatal(err)
	}
	if got := read(t, made.Cwd, "README.md"); got != "working\n" {
		t.Errorf("README.md = %q", got)
	}
}

func TestWorktreeIncludesSubmoduleChanges(t *testing.T) {
	for _, c := range []struct {
		name string
		edit func(t *testing.T, sub string)
	}{
		{"edited", func(t *testing.T, sub string) { write(t, sub, "lib.txt", "working\n") }},
		{"only a new file", func(t *testing.T, sub string) { write(t, sub, "new.txt", "new\n") }},
		{"a commit the project lacks, then an edit", func(t *testing.T, sub string) {
			write(t, sub, "lib.txt", "committed\n")
			commit(t, sub, "ahead")
			write(t, sub, "lib.txt", "working\n")
			write(t, sub, "new.txt", "new\n")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			svc, dir, into, origin := submoduleRepo(t)
			sub := filepath.Join(dir, "libs", "my lib")
			c.edit(t, sub)
			write(t, dir, "README.md", "working\n")
			state := func(root string) string {
				lib := filepath.Join(root, "libs", "my lib")
				return strings.Join([]string{output(t, root, "status", "--porcelain=v2"), output(t, lib, "status", "--porcelain"),
					output(t, lib, "rev-parse", "HEAD"), output(t, lib, "diff"), read(t, root, "README.md")}, "\n")
			}
			before := state(dir)
			made, err := svc.CreateWorktree(t.Context(), dir, "copy", into, git.WorktreeFrom{Start: git.StartLocal, IncludeChanges: true})
			if err != nil {
				t.Fatal(err)
			}
			if got := state(dir); got != before {
				t.Errorf("the source changed:\n%s\nwant:\n%s", got, before)
			}
			if got := state(made.Cwd); got != before {
				t.Errorf("the copy has:\n%s\nwant:\n%s", got, before)
			}
			if exists(filepath.Join(sub, "new.txt")) && read(t, made.Cwd, "libs", "my lib", "new.txt") != "new\n" {
				t.Error("the submodule's new file wasn't copied")
			}
			if got := output(t, filepath.Join(made.Cwd, "libs", "my lib"), "remote", "get-url", "origin"); got != origin {
				t.Errorf("the copy pushes to %s, want %s", got, origin)
			}
		})
	}
}

func TestWorktreeIncludesNestedSubmoduleChanges(t *testing.T) {
	svc, dir, into, _ := submoduleRepo(t)
	sub := filepath.Join(dir, "libs", "my lib")
	inner := filepath.Join(filepath.Dir(dir), "inner")
	initRepo(t, inner)
	write(t, inner, "inner.txt", "inner\n")
	commit(t, inner, "inner")
	gitCmd(t, sub, "-c", "protocol.file.allow=always", "submodule", "add", inner, "inner")
	commit(t, sub, "inner")
	commit(t, dir, "inner")
	write(t, filepath.Join(sub, "inner"), "inner.txt", "working\n")

	made, err := svc.CreateWorktree(t.Context(), dir, "copy", into, git.WorktreeFrom{Start: git.StartLocal, IncludeChanges: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := read(t, made.Cwd, "libs", "my lib", "inner", "inner.txt"); got != "working\n" {
		t.Errorf("inner.txt = %q", got)
	}
}

func TestWorktreeChangesRefuseANewSubmodule(t *testing.T) {
	svc, dir, into, _ := worktreeRepo(t)
	added := filepath.Join(filepath.Dir(dir), "added")
	initRepo(t, added)
	write(t, added, "a.txt", "a\n")
	commit(t, added, "a")
	gitCmd(t, dir, "-c", "protocol.file.allow=always", "submodule", "add", added, "added")
	_, err := svc.CreateWorktree(t.Context(), dir, "copy", into, git.WorktreeFrom{Start: git.StartLocal, IncludeChanges: true})
	if !errors.Is(err, errkind.ErrInvalid) || exists(filepath.Join(into, "project", "copy")) {
		t.Fatalf("want the new submodule refused, got %v", err)
	}
}
