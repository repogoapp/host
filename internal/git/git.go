// Package git reports on the user's projects by shelling out to the `git`
// binary, so hooks, config, credential helpers and worktrees behave exactly as
// they do for the user. Every path goes through the same containment as files.
package git

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/par"
)

const (
	// Generous for a cold repo on a spinning disk, short enough that a hung git
	// does not hold a phone's request open until it gives up.
	commandTimeout = 10 * time.Second

	// One sidebar's worth; a larger request is refused rather than fanned out.
	MaxBatch = 50

	// Concurrency across a batch. Each status is several short git invocations;
	// unbounded, fifty projects is a fork bomb on a laptop that is also running
	// an agent.
	batchWorkers = 8

	// maxBranches bounds one listing. A long-lived repo has thousands of remote
	// refs and nobody picks one by scrolling; the list is sorted by most recent
	// commit, so the cap falls on branches nobody has touched in years.
	maxBranches = 200
)

var ErrTooManyPaths = errkind.New(errkind.Invalid, "git: too many paths in one request")

// Status is one project's git state — what a sidebar row shows.
type Status struct {
	Path string `json:"path"`

	// Repo is false for a plain folder. Those are legitimate: "open a folder and
	// talk to an agent" works before anyone runs `git init`, so a non-repo is
	// reported plainly rather than as an error.
	Repo bool   `json:"repo"`
	Root string `json:"root,omitempty"`

	Branch   string `json:"branch,omitempty"`
	Detached bool   `json:"detached,omitempty"`

	// Worktree is true in a linked worktree, false in the repository's own folder.
	Worktree bool `json:"worktree,omitempty"`

	// Head is the short SHA the checkout is on. Free: it comes out of the same
	// `rev-parse` that resolves the branch, because rev-parse answers as many
	// revisions as it is given in one invocation.
	Head string `json:"head,omitempty"`

	// Remote is the branch's copy on its remote, such as origin/main. Empty
	// means there is none, which is not the same as nothing to push.
	Remote string `json:"remote,omitempty"`

	// Against Remote, or a branch here that this one follows. A branch that has
	// never been pushed has neither and reports zero for both.
	Ahead  int `json:"ahead"`
	Behind int `json:"behind"`

	Staged    int `json:"staged"`
	Unstaged  int `json:"unstaged"`
	Untracked int `json:"untracked"`

	// Error carries a per-path failure instead of failing the whole batch. One
	// project that was deleted since its last chat must not blank the sidebar.
	Error string `json:"error,omitempty"`
}

// FileChange is one changed file.
type FileChange struct {
	Path string `json:"path"`

	// Git's two-letter porcelain code, e.g. " M", "??", "A ". Passed through
	// rather than translated: it is the vocabulary every git user already reads,
	// and an invented one would need its own legend.
	Code string `json:"code"`

	Additions int  `json:"additions"`
	Deletions int  `json:"deletions"`
	Binary    bool `json:"binary,omitempty"`

	// Repo marks the root of another repository, a submodule or a nested
	// checkout: its own changes are read with this path as the project.
	Repo bool `json:"repo,omitempty"`
}

// Branch is one branch a chat could fork from. Local and remote in one type: a
// fresh clone has one local branch and every other is `origin/…`.
type Branch struct {
	// Name as a user would type it: `main`, or `origin/fix-the-drawer`.
	Name string `json:"name"`

	Remote bool `json:"remote"`

	// Current is the branch this checkout is on. Not a candidate to fork from
	// so much as the answer to "where am I".
	Current bool `json:"current"`

	// Default is the repository's own default branch, read from `origin/HEAD`.
	// It is what a base-branch picker should have selected before it opens.
	Default bool `json:"default"`

	SHA string `json:"sha"`

	// Checkout is the folder the branch is checked out in, the repository's own
	// or a worktree; empty when it's in none. git won't check it out in a second.
	Checkout string `json:"checkout,omitempty"`

	// Upstream is a local branch's copy on a remote, such as origin/main; empty
	// when it has none. The copy itself is left out of the list.
	Upstream string `json:"upstream,omitempty"`
}

type Service struct {
	paths    Folders
	mutation sync.Mutex
	fetches  fetches
}

func New(paths Folders) *Service {
	return &Service{paths: paths}
}

// Contain proves a path is a known project. Exposed for the live lane, which
// must check a path before agreeing to run git in it.
func (s *Service) Contain(path string) (string, error) { return s.paths.Contain(path) }

// Status reports on several projects at once; one round trip per project would
// be dozens of relay hops to draw one sidebar.
func (s *Service) Status(ctx context.Context, paths []string) ([]Status, error) {
	if len(paths) > MaxBatch {
		return nil, fmt.Errorf("%w: %d, max %d", ErrTooManyPaths, len(paths), MaxBatch)
	}

	return par.Map(paths, batchWorkers, func(path string) Status {
		return s.status(ctx, path)
	}), nil
}

func (s *Service) status(ctx context.Context, path string) Status {
	st := Status{Path: path}

	dir, err := s.paths.Contain(path)
	if err != nil {
		st.Error = err.Error()
		return st
	}

	// On an unborn branch this fails after printing the root.
	out, _ := Run(ctx, dir, "rev-parse", "--show-toplevel", "--short", "HEAD")
	root, head, _ := strings.Cut(strings.TrimSpace(out), "\n")
	if root == "" {
		// Not a repo is the ordinary case for a plain folder, not a failure.
		return st
	}
	st.Repo, st.Root, st.Head, st.Worktree = true, root, head, linked(root)

	// The origin is deliberately not read here: a status batch runs for fifty
	// projects every sweep.
	porcelain, err := run(ctx, dir, "status", "--porcelain=v2", "--branch", "--ahead-behind", "-z", "--untracked-files=normal")
	if err != nil {
		st.Error = err.Error()
		// A tree too large to scan in time still has a branch to show.
		if branch, err := run(ctx, dir, "rev-parse", "--abbrev-ref", "HEAD"); err == nil {
			st.setBranch(strings.TrimSpace(branch), "HEAD")
		}
		return st
	}
	upstream, counted := st.count(porcelain)
	st.findRemote(ctx, dir, upstream, counted)
	return st
}

// setBranch names the branch, or the commit when git answers with its word for
// a detached HEAD. An unborn branch, with no commit, stays unnamed.
func (st *Status) setBranch(name, detached string) {
	switch {
	case st.Head == "":
	case name == detached:
		st.Detached, st.Branch = true, st.Head
	default:
		st.Branch = name
	}
}

// findRemote names the branch's remote copy, and counts against it when git
// has not. upstream is what the branch follows, counted whether it exists.
func (st *Status) findRemote(ctx context.Context, dir, upstream string, counted bool) {
	// The ordinary pushed branch costs nothing more: this runs for every project.
	if counted && strings.HasPrefix(upstream, "origin/") {
		st.Remote = upstream
		return
	}
	if st.Detached || st.Branch == "" {
		return
	}
	if upstream == "" {
		// Follows nothing, as with no remote at all: one look for its name on
		// origin, which fails when there is none.
		branch := remoteBranch{remote: "origin", local: st.Branch}
		if ahead, behind, err := apart(ctx, dir, "HEAD", branch); err == nil {
			st.Remote, st.Ahead, st.Behind = branch.name(), ahead, behind
		}
		return
	}
	branch, ok := remoteBranchOf(ctx, dir, st.Branch)
	if !ok {
		return
	}
	st.Remote = branch.name()
	if counted && upstream == st.Remote {
		return
	}
	if ahead, behind, err := apart(ctx, dir, "HEAD", branch); err == nil {
		st.Ahead, st.Behind = ahead, behind
	}
}

// count reads `status --porcelain=v2 --branch -z`, and returns the upstream it
// names and whether git could count against it.
func (st *Status) count(porcelain string) (upstream string, counted bool) {
	fields := strings.Split(porcelain, "\x00")
	for i := 0; i < len(fields); i++ {
		kind, rest, _ := strings.Cut(fields[i], " ")
		switch kind {
		case "#":
			name, value, _ := strings.Cut(rest, " ")
			switch name {
			case "branch.head":
				st.setBranch(value, "(detached)")
			case "branch.upstream":
				upstream = value
			case "branch.ab":
				// Left out without an upstream: zero and zero is the honest answer.
				fmt.Sscanf(value, "+%d -%d", &st.Ahead, &st.Behind)
				counted = true
			}
		case "?":
			st.Untracked++
		case "1", "2", "u":
			// A file can be both staged and modified again since; it counts once
			// on each side, or what is uncommitted is under-reported.
			if rest[0] != '.' {
				st.Staged++
			}
			if rest[1] != '.' {
				st.Unstaged++
			}
			// A rename's old path follows it.
			if kind == "2" {
				i++
			}
		}
	}
	return upstream, counted
}

// Changes lists the files that differ from HEAD, working tree and index
// together, with line counts: the changes review's list and the tree's badges.
func (s *Service) Changes(ctx context.Context, path string) ([]FileChange, error) {
	dir, err := s.paths.Contain(path)
	if err != nil {
		return nil, err
	}

	// Status names paths from the repo's root; the prefix makes them the
	// folder's own, as numstat's --relative and ls-files already are.
	prefix, err := run(ctx, dir, "rev-parse", "--show-prefix")
	if err != nil {
		return nil, err
	}
	prefix = strings.TrimSpace(prefix)
	// -z, or a quoted path misses its numstat line. Untracked files come from
	// `untrackedFiles`, one per file with its lines as `Diff` counts them.
	porcelain, err := run(ctx, dir, "status", "--porcelain=v1", "-z", "--untracked-files=no", "--", ".")
	if err != nil {
		return nil, err
	}
	changes := map[string]*FileChange{}
	order := []string{}
	for _, record := range porcelainRecords(porcelain) {
		name := strings.TrimPrefix(record.path, prefix)
		if _, seen := changes[name]; !seen {
			order = append(order, name)
			changes[name] = &FileChange{Path: name}
		}
		changes[name].Code = record.code
	}

	// HEAD covers staged and unstaged in one pass; without it a staged file
	// reports zero changed lines, which reads as "nothing happened".
	base, err := diffBase(ctx, dir)
	if err != nil {
		return nil, err
	}
	if stats, err := numstat(ctx, dir, base); err == nil {
		applyNumstat(stats, changes)
	}
	untracked, err := untrackedFiles(ctx, dir)
	if err != nil {
		return nil, err
	}

	out := make([]FileChange, 0, len(order)+len(untracked))
	for _, name := range order {
		out = append(out, *changes[name])
	}
	out = append(out, untracked...)
	markRepos(dir, out)
	return out, nil
}

// porcelainRecord is one path from `status --porcelain=v1 -z`, with its
// two-letter code.
type porcelainRecord struct {
	code, path string
}

// porcelainRecords skips the old path that follows a rename or copy: the new
// one is the file.
func porcelainRecords(out string) []porcelainRecord {
	var records []porcelainRecord
	fields := strings.Split(out, "\x00")
	for i := 0; i < len(fields); i++ {
		field := fields[i]
		if len(field) < 4 {
			continue
		}
		records = append(records, porcelainRecord{code: field[:2], path: field[3:]})
		if strings.ContainsAny(field[:2], "RC") {
			i++
		}
	}
	return records
}

// markRepos flags the rows that hold their own `.git`: a folder in a nested
// checkout, a file in a submodule. One lstat per changed row, no git process;
// a nested repo's slash from ls-files is dropped so both kinds read alike.
func markRepos(dir string, files []FileChange) {
	for i := range files {
		name := strings.TrimSuffix(files[i].Path, "/")
		info, err := os.Lstat(filepath.Join(dir, name, ".git"))
		if err != nil || !(info.IsDir() || info.Mode().IsRegular()) {
			continue
		}
		files[i].Path = name
		files[i].Repo = true
	}
}

// Branches lists what a chat could fork from, most recently committed first.
// One `for-each-ref` over every ref, so local and remote arrive in one order.
func (s *Service) Branches(ctx context.Context, path string) ([]Branch, error) {
	dir, err := s.paths.Contain(path)
	if err != nil {
		return nil, err
	}

	// Tab-separated because a branch name may contain almost anything else. The
	// full refname rather than the short one: `origin/main` and `main` are only
	// tellable apart by which tree they came out of.
	const format = "%(refname)\t%(objectname:short)\t%(HEAD)\t%(symref:short)\t%(upstream)\t"
	list := func(format string) (string, error) {
		return run(ctx, dir, "for-each-ref", "--sort=-committerdate", "--format="+format, "refs/heads", "refs/remotes")
	}
	out, err := list(format + "%(worktreepath)")
	if err != nil {
		// Git before 2.23 can't say where a branch is open, and still lists them.
		out, err = list(format)
	}
	if err != nil {
		return nil, err
	}

	var branches []Branch
	locals, remotes := map[string]bool{}, map[string]bool{}
	defaultRef := ""

	for _, line := range strings.Split(out, "\n") {
		fields := strings.SplitN(line, "\t", 6)
		if len(fields) < 6 {
			continue
		}
		// `origin/HEAD` is a symbolic ref rather than a branch — it is how the
		// repository states its own default, which is the one thing a picker
		// has to know and cannot guess.
		if target := fields[3]; target != "" {
			defaultRef = target
			continue
		}

		full := fields[0]
		branch := Branch{SHA: fields[1], Current: fields[2] == "*"}
		switch {
		case strings.HasPrefix(full, "refs/heads/"):
			branch.Name = strings.TrimPrefix(full, "refs/heads/")
			locals[branch.Name] = true
			branch.Upstream, _ = strings.CutPrefix(fields[4], "refs/remotes/")
			branch.Checkout = sameFolder(dir, fields[5])
		case strings.HasPrefix(full, "refs/remotes/"):
			branch.Name, branch.Remote = strings.TrimPrefix(full, "refs/remotes/"), true
			remotes[branch.Name] = true
		default:
			continue // a tag or a note that wandered in
		}
		branches = append(branches, branch)
	}

	// `origin/main` next to `main` is one branch twice, and the local one is
	// what forking from it would actually use. Dropped after the pass rather
	// than during it, because the remote may sort ahead of its local.
	out2 := branches[:0]
	for _, branch := range branches {
		if branch.Remote && locals[withoutRemote(branch.Name)] {
			continue
		}
		// As remoteBranchOf has it: what it follows, else its name on origin.
		if !branch.Remote && !remotes[branch.Upstream] {
			branch.Upstream = ""
			if name := "origin/" + branch.Name; remotes[name] {
				branch.Upstream = name
			}
		}
		out2 = append(out2, branch)
	}
	branches = out2

	// The default is marked wherever it survived, under either name.
	if defaultRef != "" {
		local := withoutRemote(defaultRef)
		for i := range branches {
			if branches[i].Name == defaultRef || branches[i].Name == local {
				branches[i].Default = true
			}
		}
	}

	// Recency is the right order for the fifty branches nobody named, and the
	// wrong one for the two that matter: the branch you would fork from by
	// default, and the one you are standing on. Hoisted, order otherwise kept.
	sort.SliceStable(branches, func(i, j int) bool { return rank(branches[i]) < rank(branches[j]) })

	if len(branches) > maxBranches {
		branches = branches[:maxBranches]
	}
	return branches, nil
}

// sameFolder is dir's own place in another checkout of its repository, or that
// checkout's top when it lacks the folder. Empty once the checkout is gone: git
// remembers one whose folder was deleted. For a submodule's own folder git
// names its metadata instead, and a bare repository has no folder.
func sameFolder(dir, checkout string) string {
	if checkout == "" {
		return ""
	}
	checkout = filepath.FromSlash(checkout)
	if !isCheckout(checkout) {
		if checkout = checkoutOf(checkout); checkout == "" || !isCheckout(checkout) {
			return ""
		}
	}
	below, err := filepath.Rel(Root(dir), dir)
	if err != nil {
		return checkout
	}
	if info, err := os.Stat(filepath.Join(checkout, below)); err != nil || !info.IsDir() {
		return checkout
	}
	return filepath.Join(checkout, below)
}

func isCheckout(folder string) bool {
	_, err := os.Lstat(filepath.Join(folder, ".git"))
	return err == nil && !bare(Dir(folder))
}

func rank(b Branch) int {
	switch {
	case b.Default:
		return 0
	case b.Current:
		return 1
	default:
		return 2
	}
}

// withoutRemote drops the remote from `origin/release/1.2`, leaving the branch
// name — which may itself contain slashes, so only the first segment goes.
func withoutRemote(name string) string {
	_, branch, _ := strings.Cut(name, "/")
	return branch
}

// applyNumstat folds `git diff --numstat -z` output into the change set, by
// the same parse `Diff` totals, so a rename lands on its new path.
func applyNumstat(stats string, changes map[string]*FileChange) {
	for _, stat := range numstatFiles(stats) {
		change, ok := changes[stat.Path]
		if !ok {
			continue
		}
		change.Additions, change.Deletions, change.Binary = stat.Additions, stat.Deletions, stat.Binary
	}
}
