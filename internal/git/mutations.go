package git

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/errkind"
)

var (
	ErrInvalidMutation = errkind.New(errkind.Invalid, "invalid git operation")
	errDetached        = errkind.New(errkind.Invalid, "git: this checkout is not on a branch")
	ErrHasOrigin       = errkind.New(errkind.Invalid, "git: this repository already has an origin remote")
)

// Under the client's two-minute call timeout, so a slow remote fails visibly.
const networkTimeout = 110 * time.Second

type CommitPushResult struct {
	Commit string `json:"commit"`
	Branch string `json:"branch"`
	Pushed bool   `json:"pushed"`
}

// Resolve the repository root again: git invoked from a contained subfolder can affect its ancestor.
func (s *Service) mutationRoot(ctx context.Context, path string) (string, error) {
	dir, err := s.paths.Contain(path)
	if err != nil {
		return "", err
	}
	root, err := toplevel(ctx, dir)
	if err != nil {
		return "", err
	}
	return s.paths.Contain(root)
}

func branchName(ctx context.Context, dir, branch string) error {
	if branch == "" || strings.HasPrefix(branch, "-") || strings.Contains(branch, "@{") {
		return fmt.Errorf("%w: a literal branch name is required", ErrInvalidMutation)
	}
	if _, err := run(ctx, dir, "check-ref-format", "--branch", branch); err != nil {
		return fmt.Errorf("%w: invalid branch name", ErrInvalidMutation)
	}
	return nil
}

// CheckRevision refuses a client-named revision git would read as an option,
// or that cannot travel as one argument.
func CheckRevision(rev string) error {
	if strings.HasPrefix(rev, "-") || strings.ContainsAny(rev, "\x00\r\n") {
		return fmt.Errorf("%w: invalid revision %q", ErrInvalidMutation, rev)
	}
	return nil
}

func cleanTree(ctx context.Context, dir string) error {
	status, err := run(ctx, dir, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return err
	}
	if status != "" {
		return fmt.Errorf("%w: commit or discard local changes first", ErrInvalidMutation)
	}
	return nil
}

// Pull fast-forwards a clean tree; discarding local work is ResetHard.
func (s *Service) Pull(ctx context.Context, path string) error {
	s.mutation.Lock()
	defer s.mutation.Unlock()
	dir, err := s.mutationRoot(ctx, path)
	if err != nil {
		return err
	}
	if err = cleanTree(ctx, dir); err != nil {
		return err
	}
	_, err = runTimeout(ctx, dir, networkTimeout, "pull", "--ff-only", "--no-rebase")
	return err
}

func (s *Service) ResetHard(ctx context.Context, path, branch string) error {
	s.mutation.Lock()
	defer s.mutation.Unlock()
	dir, err := s.mutationRoot(ctx, path)
	if err != nil {
		return err
	}
	if err = branchName(ctx, dir, branch); err != nil {
		return err
	}
	if _, err = runTimeout(ctx, dir, networkTimeout, "fetch", "origin", "+refs/heads/"+branch+":refs/remotes/origin/"+branch); err != nil {
		return err
	}
	_, err = run(ctx, dir, "reset", "--hard", "refs/remotes/origin/"+branch, "--")
	return err
}

func (s *Service) SwitchBranch(ctx context.Context, path, branch string) error {
	s.mutation.Lock()
	defer s.mutation.Unlock()
	dir, err := s.mutationRoot(ctx, path)
	if err != nil {
		return err
	}
	if err = branchName(ctx, dir, branch); err != nil {
		return err
	}
	if err = cleanTree(ctx, dir); err != nil {
		return err
	}
	args := []string{"switch", "--", branch}
	// One that's only on a remote becomes a branch here that follows it.
	if _, here := resolve(ctx, dir, "refs/heads/"+branch); here != nil {
		if _, ok := onRemote(ctx, dir, branch); ok {
			args = []string{"switch", "--track", "--", branch}
		}
	}
	_, err = run(ctx, dir, args...)
	return err
}

func (s *Service) CreateBranch(ctx context.Context, path, name, fromRef string) error {
	s.mutation.Lock()
	defer s.mutation.Unlock()
	dir, err := s.mutationRoot(ctx, path)
	if err != nil {
		return err
	}
	if err = branchName(ctx, dir, name); err != nil {
		return err
	}
	if fromRef == "" {
		fromRef = "HEAD"
	}
	if err = CheckRevision(fromRef); err != nil {
		return err
	}
	sha, err := run(ctx, dir, "rev-parse", "--verify", "--end-of-options", fromRef+"^{commit}")
	if err != nil {
		return fmt.Errorf("%w: base reference does not name a commit", ErrInvalidMutation)
	}
	// From where HEAD stands, the switch carries local changes onto the new
	// branch, which is how a review moves its work off the trunk. Elsewhere
	// they could clash, so the tree must be clean.
	if head, _ := resolve(ctx, dir, "HEAD"); head != strings.TrimSpace(sha) {
		if err = cleanTree(ctx, dir); err != nil {
			return err
		}
	}
	_, err = run(ctx, dir, "switch", "-c", name, strings.TrimSpace(sha))
	return err
}

func (s *Service) CommitPush(ctx context.Context, path, message string) (CommitPushResult, error) {
	s.mutation.Lock()
	defer s.mutation.Unlock()
	result := CommitPushResult{}
	if strings.TrimSpace(message) == "" {
		return result, fmt.Errorf("%w: commit message is required", ErrInvalidMutation)
	}
	dir, err := s.mutationRoot(ctx, path)
	if err != nil {
		return result, err
	}
	if result.Branch, err = CurrentBranch(ctx, dir); err != nil {
		return result, fmt.Errorf("%w: switch to a branch before committing", ErrInvalidMutation)
	}
	if !hasOrigin(ctx, dir) {
		return result, fmt.Errorf("%w: attach origin before committing and pushing", ErrInvalidMutation)
	}
	head, err := commitAll(ctx, dir, message)
	if err != nil {
		return result, err
	}
	result.Commit = head
	if err = s.Push(ctx, dir, result.Branch); err != nil {
		return result, fmt.Errorf("commit %s is saved locally, but push failed: %w", head, err)
	}
	result.Pushed = true
	return result, nil
}

// commitAll stages everything (`add -A`: the worktree is ours and holds one
// chat's work) and commits it under the user's own identity, answering HEAD.
func commitAll(ctx context.Context, dir, message string) (string, error) {
	if _, err := run(ctx, dir, "add", "-A"); err != nil {
		return "", fmt.Errorf("git: add: %w", err)
	}
	// Nothing staged is not a failure: a chat whose work is already committed
	// still ships, it just has nothing to add first.
	if _, err := run(ctx, dir, "diff", "--cached", "--quiet"); err != nil {
		if _, err := run(ctx, dir, "commit", "-m", message); err != nil {
			return "", fmt.Errorf("git: commit: %w", err)
		}
	}
	return resolve(ctx, dir, "HEAD")
}

// PrepareOrigin readies a folder for a new origin: a repository of its own on
// branch, so a folder inside another checkout is inited rather than giving the
// parent an origin.
func (s *Service) PrepareOrigin(ctx context.Context, dir, branch string) error {
	s.mutation.Lock()
	defer s.mutation.Unlock()
	if err := branchName(ctx, dir, branch); err != nil {
		return err
	}
	if root, err := toplevel(ctx, dir); err != nil || !samePath(root, dir) {
		if _, err = run(ctx, dir, "init", "-b", branch); err != nil {
			return err
		}
	}
	if hasOrigin(ctx, dir) {
		return ErrHasOrigin
	}
	return nil
}

// samePath compares resolved paths: git names the top level after symlinks.
func samePath(a, b string) bool {
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	return errA == nil && errB == nil && ra == rb
}

// Head is the commit and branch dir has checked out, each "" when there's none.
func Head(ctx context.Context, dir string) (commit, branch string) {
	if out, err := run(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD"); err == nil {
		commit = strings.TrimSpace(out)
	}
	branch, _ = CurrentBranch(ctx, dir)
	return commit, branch
}

// CurrentBranch is the branch HEAD names, unborn included; errDetached when it names none.
func CurrentBranch(ctx context.Context, dir string) (string, error) {
	out, err := run(ctx, dir, "branch", "--show-current")
	if err != nil {
		return "", err
	}
	if branch := strings.TrimSpace(out); branch != "" {
		return branch, nil
	}
	return "", errDetached
}

// Push sends HEAD to origin as branch and tracks it.
func (s *Service) Push(ctx context.Context, dir, branch string) error {
	_, err := runTimeout(ctx, dir, networkTimeout, "push", "--porcelain", "--set-upstream", "origin", "HEAD:refs/heads/"+branch)
	return err
}
