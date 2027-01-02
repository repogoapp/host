package git_test

import (
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/files"
	"github.com/repogoapp/host/internal/git"
)

// pushedRepo is worktreeRepo with its branch on a remote, and another clone
// that pushes there.
func pushedRepo(t *testing.T) (svc *git.Service, dir, into, other string) {
	t.Helper()
	svc, dir, into, _ = worktreeRepo(t)
	bare := filepath.Join(filepath.Dir(dir), "remote.git")
	gitCmd(t, filepath.Dir(dir), "clone", "--bare", dir, bare)
	gitCmd(t, dir, "remote", "add", "origin", bare)
	gitCmd(t, dir, "push", "-u", "origin", "HEAD")
	other = filepath.Join(filepath.Dir(dir), "other")
	gitCmd(t, filepath.Dir(dir), "clone", bare, other)
	identify(t, other)
	return svc, dir, into, other
}

func identify(t *testing.T, dir string) {
	t.Helper()
	gitCmd(t, dir, "config", "user.email", "test@example.com")
	gitCmd(t, dir, "config", "user.name", "Test")
	gitCmd(t, dir, "config", "commit.gpgsign", "false")
}

// push commits a file in the other clone and pushes it.
func push(t *testing.T, other, file string) {
	t.Helper()
	write(t, other, file, file+"\n")
	commit(t, other, file)
	gitCmd(t, other, "push", "origin", "HEAD")
}

func status(t *testing.T, svc *git.Service, dir string) git.Status {
	t.Helper()
	got, err := svc.Status(t.Context(), []string{dir})
	if err != nil || got[0].Error != "" {
		t.Fatalf("status: %v %s", err, got[0].Error)
	}
	return got[0]
}

// wantRemote checks the remote copy status names and the counts against it.
func wantRemote(t *testing.T, when string, got git.Status, remote string, ahead, behind int) {
	t.Helper()
	if got.Remote != remote || got.Ahead != ahead || got.Behind != behind {
		t.Errorf("%s: remote %q, %d ahead, %d behind; want %q, %d, %d", when, got.Remote, got.Ahead, got.Behind, remote, ahead, behind)
	}
}

func fetch(t *testing.T, svc *git.Service, dir, branch string, want bool) git.Status {
	t.Helper()
	got, err := svc.Fetch(t.Context(), dir, branch)
	if err != nil || got.Fetched != want {
		t.Fatalf("fetch %q = %v, %v; want %v", branch, got.Fetched, err, want)
	}
	return got.Status
}

// start makes a worktree and says which of theirs.txt and mine.txt it has.
func start(t *testing.T, svc *git.Service, dir, into string, from git.WorktreeFrom) (theirs, mine bool) {
	t.Helper()
	made, err := svc.CreateWorktree(t.Context(), dir, "start", into, from)
	if err != nil {
		t.Fatalf("start from %+v: %v", from, err)
	}
	return exists(filepath.Join(made.Cwd, "theirs.txt")), exists(filepath.Join(made.Cwd, "mine.txt"))
}

func TestCreateWorktreeFromTheRemoteFetchesItAndLeavesLocalCommitsOut(t *testing.T) {
	svc, dir, into, other := pushedRepo(t)
	push(t, other, "theirs.txt")
	write(t, dir, "mine.txt", "mine\n")
	commit(t, dir, "mine")
	before := output(t, dir, "rev-parse", "HEAD")

	made, err := svc.CreateWorktree(t.Context(), dir, "from remote", into, git.WorktreeFrom{Start: git.StartRemote})
	if err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(made.Cwd, "theirs.txt")) || exists(filepath.Join(made.Cwd, "mine.txt")) {
		t.Error("want the remote's commit and not the local one")
	}
	if after := output(t, dir, "rev-parse", "HEAD"); after != before || exists(filepath.Join(dir, "theirs.txt")) {
		t.Error("the project's own checkout moved")
	}

	local := create(t, svc, dir, "from local", into)
	if exists(filepath.Join(local.Cwd, "theirs.txt")) || !exists(filepath.Join(local.Cwd, "mine.txt")) {
		t.Error("want the local commit and not the remote's")
	}
}

func TestCreateWorktreeFromARemoteOutOfReachUsesTheLastFetch(t *testing.T) {
	svc, dir, into, _ := pushedRepo(t)
	gitCmd(t, dir, "remote", "set-url", "origin", filepath.Join(filepath.Dir(dir), "gone.git"))
	write(t, dir, "mine.txt", "mine\n")
	commit(t, dir, "mine")

	wantRemote(t, "out of reach", fetch(t, svc, dir, "", false), "origin/main", 1, 0)
	made, err := svc.CreateWorktree(t.Context(), dir, "offline", into, git.WorktreeFrom{Start: git.StartRemote})
	if err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(made.Cwd, "mine.txt")) || !exists(filepath.Join(made.Cwd, "README.md")) {
		t.Error("want the last fetched commit")
	}
}

func TestCreateWorktreeRefusesAStartItDoesNotHave(t *testing.T) {
	svc, dir, into, _ := worktreeRepo(t)
	if _, err := svc.CreateWorktree(t.Context(), dir, "none", into, git.WorktreeFrom{Start: git.StartRemote}); errkind.Of(err) != errkind.Invalid {
		t.Errorf("no remote: %v", err)
	}
	if _, err := svc.CreateWorktree(t.Context(), dir, "what", into, git.WorktreeFrom{Start: "yesterday"}); !errors.Is(err, git.ErrInvalidMutation) {
		t.Errorf("unknown start: %v", err)
	}
	if exists(into) {
		t.Error("a refusal made a folder")
	}
}

func TestStatusNamesTheRemoteCopyAndCountsAgainstIt(t *testing.T) {
	svc, dir, _, other := pushedRepo(t)
	wantRemote(t, "in step", status(t, svc, dir), "origin/main", 0, 0)
	push(t, other, "theirs.txt")
	wantRemote(t, "before a fetch", status(t, svc, dir), "origin/main", 0, 0)
	wantRemote(t, "fetched", fetch(t, svc, dir, "", true), "origin/main", 0, 1)
	write(t, dir, "mine.txt", "mine\n")
	commit(t, dir, "mine")
	wantRemote(t, "apart", status(t, svc, dir), "origin/main", 1, 1)

	gitCmd(t, dir, "switch", "-c", "feature")
	wantRemote(t, "never pushed", fetch(t, svc, dir, "", false), "", 0, 0)
	// git counts against a branch here, which is no remote copy.
	gitCmd(t, dir, "branch", "--set-upstream-to", "main")
	wantRemote(t, "follows a local branch", status(t, svc, dir), "", 0, 0)
	gitCmd(t, dir, "branch", "--set-upstream-to", "origin/main")
	wantRemote(t, "another name", status(t, svc, dir), "origin/main", 1, 1)
	// Pushed without -u: nothing links them but the name.
	gitCmd(t, dir, "branch", "--unset-upstream")
	gitCmd(t, dir, "push", "origin", "feature")
	wantRemote(t, "pushed, not linked", status(t, svc, dir), "origin/feature", 0, 0)
	write(t, dir, "more.txt", "more\n")
	commit(t, dir, "more")
	wantRemote(t, "not linked, one more", status(t, svc, dir), "origin/feature", 1, 0)

	gitCmd(t, dir, "switch", "--detach")
	wantRemote(t, "detached", fetch(t, svc, dir, "", false), "", 0, 0)
}

func TestStatusNamesARemoteThatIsNotOrigin(t *testing.T) {
	svc, dir, _, _ := pushedRepo(t)
	gitCmd(t, dir, "remote", "rename", "origin", "up/stream")
	write(t, dir, "mine.txt", "mine\n")
	commit(t, dir, "mine")
	wantRemote(t, "renamed", fetch(t, svc, dir, "main", true), "up/stream/main", 1, 0)
}

func TestStatusOfAPlainFolderHasNoRemote(t *testing.T) {
	svc, dir, _, _ := worktreeRepo(t)
	if err := os.RemoveAll(filepath.Join(dir, ".git")); err != nil {
		t.Fatal(err)
	}
	if got := fetch(t, svc, dir, "", false); got != (git.Status{Path: dir}) {
		t.Errorf("plain folder: %+v", got)
	}
}

func TestStatusSaysWhichFolderIsAWorktree(t *testing.T) {
	svc, dir, into, _ := worktreeRepo(t)
	made := create(t, svc, dir, "linked", into)
	if status(t, svc, dir).Worktree || !status(t, svc, made.Cwd).Worktree {
		t.Error("want the worktree marked and the project's own folder not")
	}
}

// Auto never leaves a commit here behind, and is otherwise the remote's.
func TestCreateWorktreeAuto(t *testing.T) {
	auto := git.WorktreeFrom{Start: git.StartAuto}
	svc, dir, into, other := pushedRepo(t)
	push(t, other, "theirs.txt")
	if theirs, _ := start(t, svc, dir, into, auto); !theirs {
		t.Error("nothing unpushed: want the remote's commit, fetched")
	}
	write(t, dir, "mine.txt", "mine\n")
	commit(t, dir, "mine")
	if theirs, mine := start(t, svc, dir, into, auto); theirs || !mine {
		t.Error("unpushed: want the commit here")
	}
	gitCmd(t, dir, "switch", "-c", "feature")
	if _, mine := start(t, svc, dir, into, auto); !mine {
		t.Error("never pushed: want the commit here")
	}
	gitCmd(t, dir, "switch", "--detach")
	if _, mine := start(t, svc, dir, into, auto); !mine {
		t.Error("detached: want the commit here")
	}
}

// A commit pushed and then rewritten away on the remote is only here.
func TestCreateWorktreeAutoKeepsWhatTheRemoteDropped(t *testing.T) {
	svc, dir, into, other := pushedRepo(t)
	write(t, dir, "mine.txt", "mine\n")
	commit(t, dir, "mine")
	gitCmd(t, dir, "push")
	write(t, other, "theirs.txt", "theirs\n")
	commit(t, other, "theirs")
	gitCmd(t, other, "push", "--force", "origin", "HEAD")
	if _, mine := start(t, svc, dir, into, git.WorktreeFrom{Start: git.StartAuto}); !mine {
		t.Error("want the commit only this copy still has")
	}
}

// The branch named is the start, whatever the folder is on by then.
func TestCreateWorktreeFromANamedBranch(t *testing.T) {
	svc, dir, into, other := pushedRepo(t)
	gitCmd(t, dir, "switch", "-c", "feature")
	write(t, dir, "mine.txt", "mine\n")
	commit(t, dir, "mine")
	gitCmd(t, dir, "switch", "main")
	gitCmd(t, other, "switch", "-c", "fix/login")
	push(t, other, "theirs.txt")
	gitCmd(t, dir, "fetch")
	push(t, other, "later.txt")

	if _, mine := start(t, svc, dir, into, git.WorktreeFrom{Start: git.StartLocal, Branch: "feature"}); !mine {
		t.Error("local: want feature's commit")
	}
	if _, mine := start(t, svc, dir, into, git.WorktreeFrom{Start: git.StartAuto, Branch: "feature"}); !mine {
		t.Error("auto: want feature's commit")
	}
	for _, how := range []git.WorktreeStart{git.StartRemote, git.StartAuto} {
		made, err := svc.CreateWorktree(t.Context(), dir, "remote only", into, git.WorktreeFrom{Start: how, Branch: "origin/fix/login"})
		if err != nil || !exists(filepath.Join(made.Cwd, "later.txt")) {
			t.Errorf("%s from a branch only on the remote: %v; want its newest commit", how, err)
		}
	}
	for _, from := range []git.WorktreeFrom{
		{Start: git.StartLocal, Branch: "gone"}, {Start: git.StartAuto, Branch: "gone"}, {Start: git.StartRemote, Branch: "feature"},
		{Start: git.StartLocal, Branch: "origin/fix/login"}, {Start: git.StartLocal, Branch: "--detach"}, {Start: git.StartLocal, Branch: "main~1"},
	} {
		if _, err := svc.CreateWorktree(t.Context(), dir, "refused", into, from); errkind.Of(err) != errkind.Invalid {
			t.Errorf("%+v: %v, want a refusal", from, err)
		}
	}
	if exists(filepath.Join(into, "project", "refused")) {
		t.Error("a refusal made a folder")
	}
}

func TestBranchesSayWhereTheyAreOpenAndTheirRemoteCopy(t *testing.T) {
	svc, dir, into, other := pushedRepo(t)
	made := create(t, svc, dir, "linked", into)
	gitCmd(t, dir, "branch", "free")
	gitCmd(t, dir, "push", "origin", "free")
	gitCmd(t, dir, "branch", "follows", "--track", "main")
	gitCmd(t, other, "switch", "-c", "theirs")
	push(t, other, "theirs.txt")
	gitCmd(t, dir, "fetch")
	gone := create(t, svc, dir, "gone", into)
	if err := os.RemoveAll(gone.Cwd); err != nil {
		t.Fatal(err)
	}

	for _, from := range []string{dir, made.Cwd} {
		branches, err := svc.Branches(t.Context(), from)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string][2]string{}
		for _, b := range branches {
			got[b.Name] = [2]string{b.Checkout, b.Upstream}
		}
		want := map[string][2]string{
			"main": {dir, "origin/main"}, "linked": {made.Cwd, ""}, "free": {"", "origin/free"}, "follows": {"", ""},
			"origin/theirs": {"", ""}, "gone": {"", ""},
		}
		if !maps.Equal(got, want) {
			t.Errorf("from %s:\n got %v\nwant %v", from, got, want)
		}
	}
}

// A project below its repository's top moves to the same folder elsewhere.
func TestBranchesOpenTheProjectsOwnFolder(t *testing.T) {
	svc, dir, into, _ := worktreeRepo(t)
	if err := os.MkdirAll(filepath.Join(dir, "apps", "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, dir, "apps/web/a.txt", "a\n")
	commit(t, dir, "web")
	create(t, svc, dir, "linked", into)
	branches, err := svc.Branches(t.Context(), filepath.Join(dir, "apps", "web"))
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range branches {
		if b.Name == "linked" && b.Checkout != filepath.Join(into, "project", "linked", "apps", "web") {
			t.Errorf("checkout %s", b.Checkout)
		}
	}
}

// A submodule keeps its metadata in its parent, which git names where it means
// the submodule's own folder.
func TestWorktreesOfASubmodule(t *testing.T) {
	_, parent, into, _ := worktreeRepo(t)
	library := filepath.Join(filepath.Dir(parent), "library")
	initRepo(t, library)
	write(t, library, "lib.txt", "one\n")
	commit(t, library, "one")
	gitCmd(t, parent, "-c", "protocol.file.allow=always", "submodule", "add", "--name", "core lib", library, "libs/my lib")
	dir := filepath.Join(parent, "libs", "my lib")
	svc := git.New(files.New(files.Config{Roots: worktreeRoots{dir, into}}))

	made := create(t, svc, dir, "linked", into)
	if want := filepath.Join(into, "my lib", "linked"); made.Cwd != want {
		t.Errorf("made in %s, want %s", made.Cwd, want)
	}
	// Named for the repository from a worktree of it too.
	if nested := create(t, svc, made.Cwd, "nested", into); filepath.Dir(nested.Cwd) != filepath.Join(into, "my lib") {
		t.Errorf("a worktree's worktree is in %s", nested.Cwd)
	}
	if got := git.MainCheckout(made.Cwd); got != dir {
		t.Errorf("MainCheckout = %s, want %s", got, dir)
	}
	for _, from := range []string{dir, made.Cwd} {
		branches, err := svc.Branches(t.Context(), from)
		if err != nil {
			t.Fatal(err)
		}
		for _, b := range branches {
			if b.Name == "main" && b.Checkout != dir {
				t.Errorf("from %s, main is open in %q, want %s", from, b.Checkout, dir)
			}
		}
	}
	if err := svc.DiscardWorktree(t.Context(), made); err != nil {
		t.Fatal(err)
	}
	if exists(made.Cwd) || output(t, dir, "branch", "--list", "linked") != "" {
		t.Error("discarding left the folder or the branch")
	}
}

func TestWorktreesOfABareRepository(t *testing.T) {
	// Also named .git, with its worktrees beside it: a common layout.
	for _, name := range []string{"bare.git", "app/.git"} {
		t.Run(name, func(t *testing.T) {
			_, dir, into, _ := worktreeRepo(t)
			base := filepath.Dir(dir)
			bare := filepath.Join(base, filepath.FromSlash(name))
			gitCmd(t, base, "clone", "--bare", dir, bare)
			first := filepath.Join(filepath.Dir(bare), "first")
			gitCmd(t, bare, "worktree", "add", "-b", "first", first)
			svc := git.New(files.New(files.Config{Roots: worktreeRoots{first, into}}))
			if got := git.MainCheckout(first); got != first {
				t.Errorf("MainCheckout = %s, want itself", got)
			}
			branches, err := svc.Branches(t.Context(), first)
			if err != nil {
				t.Fatal(err)
			}
			for _, b := range branches {
				if want := map[string]string{"first": first}[b.Name]; b.Checkout != want {
					t.Errorf("%s is open in %q, want %q", b.Name, b.Checkout, want)
				}
			}
			made := create(t, svc, first, "second", into)
			if err := svc.DiscardWorktree(t.Context(), made); err != nil {
				t.Fatal(err)
			}
			if exists(made.Cwd) || output(t, first, "branch", "--list", "second") != "" {
				t.Error("discarding left the folder or the branch")
			}
		})
	}
}

// Git before 2.23 refuses a format it doesn't know.
func TestBranchesOnAnOlderGit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in is a shell script")
	}
	svc, dir := repo(t)
	real, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := "#!/bin/sh\ncase \"$*\" in *worktreepath*) echo 'fatal: unknown field name: worktreepath' >&2; exit 128;; esac\nexec '" + real + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	branches, err := svc.Branches(t.Context(), dir)
	if err != nil || len(branches) != 1 || branches[0].Name != "main" || branches[0].Checkout != "" {
		t.Errorf("branches %+v, %v", branches, err)
	}
}

func TestSwitchingToABranchOnAnyRemoteFollowsIt(t *testing.T) {
	svc, dir, _, other := pushedRepo(t)
	gitCmd(t, other, "switch", "-c", "team/theirs")
	push(t, other, "theirs.txt")
	gitCmd(t, dir, "remote", "rename", "origin", "fork")
	gitCmd(t, dir, "fetch", "fork")
	if err := svc.SwitchBranch(t.Context(), dir, "fork/team/theirs"); err != nil {
		t.Fatal(err)
	}
	if got := status(t, svc, dir); got.Branch != "team/theirs" || got.Remote != "fork/team/theirs" {
		t.Errorf("on %s, following %s", got.Branch, got.Remote)
	}
}

func TestCreateWorktreeWithNoCommitSaysSo(t *testing.T) {
	_, dir, into, _ := worktreeRepo(t)
	empty := filepath.Join(filepath.Dir(dir), "empty")
	initRepo(t, empty)
	svc := git.New(files.New(files.Config{Roots: worktreeRoots{empty, into}}))
	_, err := svc.CreateWorktree(t.Context(), empty, "early", into, git.WorktreeFrom{Start: git.StartAuto, Branch: "main"})
	if err == nil || !strings.Contains(err.Error(), "first commit") {
		t.Errorf("got %v", err)
	}
}

// The remote can record a submodule commit that only the submodule's own
// remote has.
func TestCreateWorktreeFromTheRemoteFetchesASubmoduleCommitNotHere(t *testing.T) {
	svc, dir, into, _ := worktreeRepo(t)
	base := filepath.Dir(dir)
	library := filepath.Join(base, "library")
	initRepo(t, library)
	write(t, library, "lib.txt", "one\n")
	commit(t, library, "one")
	gitCmd(t, dir, "-c", "protocol.file.allow=always", "submodule", "add", library, "lib")
	commit(t, dir, "submodule")
	bare := filepath.Join(base, "remote.git")
	gitCmd(t, base, "clone", "--bare", dir, bare)
	gitCmd(t, dir, "remote", "add", "origin", bare)
	gitCmd(t, dir, "push", "-u", "origin", "HEAD")

	write(t, library, "lib.txt", "two\n")
	commit(t, library, "two")
	newer := output(t, library, "rev-parse", "HEAD")
	other := filepath.Join(base, "other")
	gitCmd(t, base, "clone", bare, other)
	identify(t, other)
	gitCmd(t, other, "update-index", "--cacheinfo", "160000,"+newer+",lib")
	gitCmd(t, other, "commit", "-m", "newer lib")
	gitCmd(t, other, "push", "origin", "HEAD")

	made, err := svc.CreateWorktree(t.Context(), dir, "newer", into, git.WorktreeFrom{Start: git.StartRemote})
	if err != nil {
		t.Fatal(err)
	}
	if got := read(t, made.Cwd, "lib", "lib.txt"); got != "two\n" {
		t.Errorf("lib.txt = %q", got)
	}
	if got := output(t, made.Cwd, "status", "--porcelain"); got != "" {
		t.Errorf("a new worktree has changes: %s", got)
	}
	if got := output(t, made.Cwd, "remote", "get-url", "origin"); got != bare {
		t.Errorf("the project's origin became %s", got)
	}
	if got := read(t, dir, "lib", "lib.txt"); got != "one\n" {
		t.Errorf("the original submodule changed: %q", got)
	}
}
