package git

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/files"
)

var (
	errNoCommits    = errkind.New(errkind.Invalid, "git: a worktree needs a first commit to start from")
	errNoBranch     = errkind.New(errkind.Invalid, "git: there is no such branch here to start from")
	errNotWorktree  = errkind.New(errkind.Invalid, "git: this folder is not a worktree")
	errNotCloned    = errors.New("git made no copy of it")
	ErrUnsavedFiles = errkind.New(errkind.Invalid, "git: this worktree has uncommitted changes")
)

// Checking out every file of a large repository, or copying a submodule's
// history, outlives an ordinary command.
const worktreeTimeout = 5 * time.Minute

// Folders is the path guard, and what deletes a project's folder.
type Folders interface {
	files.Container
	DeleteProject(path string) error
}

// Worktree is a new linked worktree, on a branch of its own.
type Worktree struct {
	// Cwd is where a chat runs: path's own folder in the worktree, below its
	// top when path is a folder inside the repository.
	Cwd    string
	Branch string
	Commit string
	// root is its top, and source the checkout it was made from.
	root, source string
}

// WorktreeFrom is the commit a new worktree starts from.
type WorktreeFrom struct {
	Start WorktreeStart
	// Branch is the one to start from, as Branches names it; empty for the one
	// the folder is on.
	Branch string
	// IncludeChanges copies the folder's uncommitted changes, its submodules'
	// too. Only from the branch the folder is on, which they were made on.
	IncludeChanges bool
}

// WorktreeStart is which copy of the branch.
type WorktreeStart string

const (
	// StartLocal is the branch's latest commit here, pushed or not.
	StartLocal WorktreeStart = "local"
	// StartRemote is the latest commit of the branch's copy on its remote,
	// fetched first. Out of reach, it's the last one fetched.
	StartRemote WorktreeStart = "remote"
	// StartAuto is the remote's, unless that would leave commits here behind
	// or the branch has no copy there.
	StartAuto WorktreeStart = "auto"
)

func (WorktreeStart) Values() []string {
	return []string{string(StartLocal), string(StartRemote), string(StartAuto)}
}

// CreateWorktree checks the commit from names out into `<into>/<repository>/<branch>`,
// on a new branch named after name. A name in use gets a number. Local edits
// are copied only on request. A failure removes the folder and branch it made.
func (s *Service) CreateWorktree(ctx context.Context, path, name, into string, from WorktreeFrom) (made Worktree, err error) {
	if values := from.Start.Values(); !slices.Contains(values, string(from.Start)) {
		return Worktree{}, fmt.Errorf("%w: a worktree starts from %s, not %q", ErrInvalidMutation, strings.Join(values, ", "), from.Start)
	}
	if from.IncludeChanges {
		if err := s.checkWorktreeChanges(ctx, path, from.Branch); err != nil {
			return Worktree{}, err
		}
	}
	start, err := s.startRef(ctx, path, from)
	if err != nil {
		return Worktree{}, err
	}
	made, err = s.placeWorktree(ctx, path, name, into, start, from.Branch)
	if err != nil {
		return Worktree{}, err
	}
	// The network before and the checkout after are outside the lock, which
	// every project's commits and switches wait on.
	defer func() {
		if err != nil {
			err = errors.Join(err, undoWorktree(context.WithoutCancel(ctx), made, true))
			made = Worktree{}
		}
	}()
	if _, err = runTimeout(ctx, made.source, worktreeTimeout, "worktree", "add", made.root, made.Branch); err != nil {
		return made, err
	}
	if err = s.copySubmodules(ctx, made.source, made.root); err != nil {
		return made, err
	}
	if from.IncludeChanges {
		err = s.copyWorktreeChanges(ctx, made.source, made.root)
	}
	return made, err
}

// placeWorktree picks a free name and makes the folder and the branch, each on
// its own, so undoing never removes what was already there.
func (s *Service) placeWorktree(ctx context.Context, path, name, into, start, from string) (Worktree, error) {
	s.mutation.Lock()
	defer s.mutation.Unlock()
	source, err := s.mutationRoot(ctx, path)
	if err != nil {
		return Worktree{}, err
	}
	commit, err := resolve(ctx, source, start+"^{commit}")
	if err != nil {
		if _, err := resolve(ctx, source, "HEAD^{commit}"); err == nil && from != "" {
			return Worktree{}, fmt.Errorf("%w: %s", errNoBranch, from)
		}
		return Worktree{}, errNoCommits
	}
	below, err := committedFolder(ctx, s.paths, source, path, commit)
	if err != nil {
		return Worktree{}, err
	}

	parent := filepath.Join(into, filepath.Base(MainCheckout(source)))
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return Worktree{}, fmt.Errorf("git: create the worktrees folder: %w", err)
	}
	// Resolved, as git records worktrees and the project list carries paths.
	if parent, err = filepath.EvalSymlinks(parent); err != nil {
		return Worktree{}, err
	}
	branch, err := freeName(ctx, source, parent, slug(name))
	if err != nil {
		return Worktree{}, err
	}
	root := filepath.Join(parent, branch)
	if err := os.Mkdir(root, 0o755); err != nil {
		return Worktree{}, fmt.Errorf("git: create the worktree's folder: %w", err)
	}
	made := Worktree{Cwd: filepath.Join(root, below), Branch: branch, Commit: commit, root: root, source: source}
	if _, err := run(ctx, source, "branch", "--no-track", branch, commit); err != nil {
		return Worktree{}, errors.Join(err, undoWorktree(context.WithoutCancel(ctx), made, false))
	}
	return made, nil
}

// DiscardWorktree removes a worktree nothing has run in yet, with its branch.
func (s *Service) DiscardWorktree(ctx context.Context, made Worktree) error {
	s.mutation.Lock()
	defer s.mutation.Unlock()
	if made.root == "" || !linked(made.root) {
		return errNotWorktree
	}
	return undoWorktree(ctx, made, true)
}

// DeleteWorktree moves the worktree path is in to the Trash, or deletes it
// where there is none. Its branch stays, and so do its commits. Uncommitted
// changes are ErrUnsavedFiles unless discard says they may go.
func (s *Service) DeleteWorktree(ctx context.Context, path string, discard bool) error {
	s.mutation.Lock()
	defer s.mutation.Unlock()
	dir, err := s.paths.Contain(path)
	if err != nil {
		return err
	}
	root := Root(dir)
	if root == "" || !linked(root) {
		return errNotWorktree
	}
	if !discard {
		status, err := run(ctx, root, "status", "--porcelain", "--untracked-files=normal", "--ignore-submodules=none")
		if err != nil {
			return err
		}
		if status != "" {
			return ErrUnsavedFiles
		}
	}
	return s.paths.DeleteProject(root)
}

// linked reports whether checkout is a linked worktree. A submodule's `.git` is
// a file too, but only a linked worktree's metadata names a common one.
func linked(checkout string) bool {
	_, err := os.Stat(filepath.Join(Dir(checkout), "commondir"))
	return err == nil
}

// committedFolder is path below root, "." for root itself. One the commit
// lacks would not exist in the worktree.
func committedFolder(ctx context.Context, paths files.Container, root, path, commit string) (string, error) {
	dir, err := paths.Contain(path)
	if err != nil {
		return "", err
	}
	below, err := filepath.Rel(root, dir)
	if err != nil || below == "." {
		return below, err
	}
	if _, err := resolve(ctx, root, commit+":"+filepath.ToSlash(below)); err != nil {
		return "", fmt.Errorf("%w: the commit a worktree would start from has no folder %s", ErrInvalidMutation, below)
	}
	return below, nil
}

// slugMaxRunes keeps a folder name short enough for a terminal's prompt.
const slugMaxRunes = 50

// slug is a title as a branch and folder name: "Fix Login Flash" is
// fix-login-flash. Letters of every script stay, which git and disks accept.
func slug(title string) string {
	words := strings.FieldsFunc(strings.ToLower(title), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsMark(r) && !unicode.IsDigit(r)
	})
	out := ""
	for _, word := range words {
		next := strings.TrimPrefix(out+"-"+word, "-")
		if len([]rune(next)) > slugMaxRunes {
			if out == "" {
				out = string([]rune(word)[:slugMaxRunes])
			}
			break
		}
		out = next
	}
	if out == "" {
		return "worktree"
	}
	return out
}

// freeName is name, numbered when a branch here or on a remote, a folder in
// parent, or a worktree whose folder is in the Trash has it.
func freeName(ctx context.Context, root, parent, name string) (string, error) {
	refs, err := run(ctx, root, "for-each-ref", "--format=%(refname)", "refs/heads", "refs/remotes")
	if err != nil {
		return "", err
	}
	worktrees, err := run(ctx, root, "worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	var branches []string
	for ref := range strings.Lines(refs) {
		ref = strings.TrimSpace(ref)
		if remote, ok := strings.CutPrefix(ref, "refs/remotes/"); ok {
			_, ref, _ = strings.Cut(remote, "/")
		}
		branches = append(branches, strings.TrimPrefix(ref, "refs/heads/"))
	}
	var folders []string
	for line := range strings.Lines(worktrees) {
		if folder, ok := strings.CutPrefix(strings.TrimSpace(line), "worktree "); ok {
			folders = append(folders, filepath.FromSlash(folder))
		}
	}
	free := func(name string) bool {
		for _, branch := range branches {
			// Without case, as Mac and Windows disks compare names, and git
			// can't keep `a` beside `a/b`.
			first, _, _ := strings.Cut(branch, "/")
			if strings.EqualFold(branch, name) || strings.EqualFold(first, name) {
				return false
			}
		}
		dir := filepath.Join(parent, name)
		for _, folder := range folders {
			if strings.EqualFold(folder, dir) {
				return false
			}
		}
		_, err := os.Lstat(dir)
		return errors.Is(err, os.ErrNotExist)
	}
	candidate := name
	for i := 2; !free(candidate); i++ {
		candidate = fmt.Sprintf("%s-%d", name, i)
	}
	return candidate, branchName(ctx, root, candidate)
}

// undoWorktree removes a worktree that could not be finished. Never `git
// worktree prune`: it would also forget worktrees that are in the Trash.
func undoWorktree(ctx context.Context, made Worktree, branched bool) error {
	// Fails when git never recorded it, which leaves only the folder.
	_, _ = runTimeout(ctx, made.source, worktreeTimeout, "worktree", "remove", "--force", made.root)
	err := os.RemoveAll(made.root)
	if branched {
		_, branchErr := run(ctx, made.source, "branch", "-D", made.Branch)
		err = errors.Join(err, branchErr)
	}
	return err
}

// copySubmodules fills in the submodules from has checked out, each as its own
// copy of the one there: that works offline and holds commits not pushed yet.
// Never a linked worktree of it, because `git submodule update` in one points
// the original's settings at the copy and breaks the original.
func (s *Service) copySubmodules(ctx context.Context, from, to string) error {
	if _, err := os.Stat(filepath.Join(to, ".gitmodules")); err != nil {
		return nil
	}
	// Exits 1 when the file lists none.
	listed, _ := run(ctx, to, "config", "-z", "--file", ".gitmodules", "--get-regexp", `^submodule\..*\.path$`)
	for entry := range strings.SplitSeq(listed, "\x00") {
		key, sub, ok := strings.Cut(entry, "\n")
		if !ok {
			continue
		}
		source, err := s.paths.Contain(filepath.Join(from, filepath.FromSlash(sub)))
		if err != nil || Root(source) != source {
			continue // not checked out there either
		}
		name := strings.TrimSuffix(strings.TrimPrefix(key, "submodule."), ".path")
		copied := filepath.Join(to, filepath.FromSlash(sub))
		update := func() error {
			_, err := runTimeout(ctx, to, worktreeTimeout,
				"-c", "protocol.file.allow=always", "-c", "submodule."+name+".url="+source,
				"submodule", "update", "--init", "--", sub)
			return err
		}
		updateErr := update()
		// Cloned, even when the commit wasn't there to check out. Otherwise git
		// would take copied for a folder of the project, and change its origin.
		if Root(copied) != copied {
			return fmt.Errorf("copy submodule %s: %w", sub, cmp.Or(updateErr, errNotCloned))
		}
		if err := sameOrigin(ctx, source, copied); err != nil {
			return fmt.Errorf("copy submodule %s: %w", sub, err)
		}
		if updateErr != nil {
			// A commit fetched from the project's remote can record one of the
			// submodule's that isn't here yet.
			if _, err := runTimeout(ctx, copied, networkTimeout, "fetch", "origin"); err != nil {
				return fmt.Errorf("copy submodule %s: %w", sub, updateErr)
			}
			if err := update(); err != nil {
				return fmt.Errorf("copy submodule %s: %w", sub, err)
			}
		}
		if err := s.copySubmodules(ctx, source, copied); err != nil {
			return err
		}
	}
	return nil
}

// sameOrigin points a copy at its source's origin. Left on the source, a push
// from the copy would land in the user's own checkout.
func sameOrigin(ctx context.Context, source, copied string) error {
	if !hasOrigin(ctx, source) {
		_, err := run(ctx, copied, "remote", "remove", "origin")
		return err
	}
	// The setting, not `remote get-url`, which applies the user's insteadOf.
	url, err := run(ctx, source, "config", "--get", "remote.origin.url")
	if err != nil {
		return err
	}
	_, err = run(ctx, copied, "remote", "set-url", "origin", strings.TrimSpace(url))
	return err
}
