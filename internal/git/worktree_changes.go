package git

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/repogoapp/host/internal/errkind"
)

var (
	errConflicts     = errkind.New(errkind.Invalid, "git: resolve the merge conflicts before including uncommitted changes")
	errOtherBranch   = errkind.New(errkind.Invalid, "git: uncommitted changes go only with the branch this folder is on")
	errNewSubmodule  = errkind.New(errkind.Invalid, "git: commit the added, moved or removed submodule before including uncommitted changes")
	errChangesDiffer = errkind.New(errkind.Invalid, "git: the uncommitted changes don't fit the branch's latest commit. Start from Local or turn off Include Uncommitted Changes")
)

// changedSubmodule is a submodule with commits or edits its project hasn't
// committed.
type changedSubmodule struct {
	path string // below its project's top
	// recorded is the commit the project's own last commit has for it.
	recorded string
}

// checkWorktreeChanges refuses what copyWorktreeChanges can't copy, before
// anything is made.
func (s *Service) checkWorktreeChanges(ctx context.Context, path, branch string) error {
	dir, err := s.paths.Contain(path)
	if err != nil {
		return err
	}
	if branch != "" {
		head, err := run(ctx, dir, "symbolic-ref", "--quiet", "--short", "HEAD")
		if err != nil || strings.TrimSpace(head) != branch {
			return errOtherBranch
		}
	}
	return s.checkChanges(ctx, Root(dir))
}

func (s *Service) checkChanges(ctx context.Context, source string) error {
	changed, err := changedSubmodules(ctx, source)
	if err != nil {
		return err
	}
	for _, sub := range changed {
		from, err := s.paths.Contain(filepath.Join(source, filepath.FromSlash(sub.path)))
		if err != nil {
			return err
		}
		if err := s.checkChanges(ctx, from); err != nil {
			return err
		}
	}
	return nil
}

func changedSubmodules(ctx context.Context, source string) ([]changedSubmodule, error) {
	status, err := run(ctx, source, "status", "--porcelain=v2", "-z", "--ignore-submodules=none", "--untracked-files=no")
	if err != nil {
		return nil, err
	}
	var changed []changedSubmodule
	for entry := range strings.SplitSeq(status, "\x00") {
		if strings.HasPrefix(entry, "u ") {
			return nil, errConflicts
		}
		// 1 <XY> <sub> <mH> <mI> <mW> <hH> <hI> <path>; 2 is a rename.
		fields := strings.SplitN(entry, " ", 9)
		if len(fields) < 9 || fields[0] != "1" && fields[0] != "2" || !strings.HasPrefix(fields[2], "S") {
			continue
		}
		if fields[0] == "2" || strings.ContainsAny(fields[1], "ADT") {
			return nil, errNewSubmodule
		}
		changed = append(changed, changedSubmodule{path: fields[8], recorded: fields[6]})
	}
	return changed, nil
}

// copyWorktreeChanges copies source's uncommitted edits and new files into
// target, a fresh checkout, and does the same in each submodule. Nothing in
// source changes.
func (s *Service) copyWorktreeChanges(ctx context.Context, source, target string) error {
	changed, err := changedSubmodules(ctx, source)
	if err != nil {
		return err
	}
	if err := copyChangedFiles(ctx, source, target); err != nil {
		return err
	}
	for _, sub := range changed {
		if err := s.copySubmoduleChanges(ctx, source, target, sub); err != nil {
			return fmt.Errorf("copy changes in submodule %s: %w", sub.path, err)
		}
	}
	return nil
}

func (s *Service) copySubmoduleChanges(ctx context.Context, source, target string, sub changedSubmodule) error {
	from, err := s.paths.Contain(filepath.Join(source, filepath.FromSlash(sub.path)))
	if err != nil {
		return err
	}
	to := filepath.Join(target, filepath.FromSlash(sub.path))
	// The start's commit can lack it. Git would take to for a folder of the
	// project and change that instead.
	if Root(from) != from || Root(to) != to {
		return errChangesDiffer
	}
	head, err := resolve(ctx, from, "HEAD^{commit}")
	if err != nil {
		return err
	}
	// Commits made in it that the project hasn't recorded are uncommitted
	// changes of the project's.
	if head != sub.recorded {
		if _, err := runTimeout(ctx, to, worktreeTimeout, "fetch", "--no-tags", "--no-recurse-submodules", from, "HEAD"); err != nil {
			return err
		}
		if _, err := runTimeout(ctx, to, worktreeTimeout, "checkout", "--detach", head); err != nil {
			return err
		}
		if err := s.copySubmodules(ctx, from, to); err != nil {
			return err
		}
	}
	return s.copyWorktreeChanges(ctx, from, to)
}

// copyChangedFiles copies one repository's own files, its submodules left out.
// A private index lets Git include new files in one binary patch without
// staging them in the user's checkout. Keep the patch on disk for large files.
// Applying it only in the new checkout leaves the original index and files alone.
func copyChangedFiles(ctx context.Context, source, target string) error {
	tmp, err := os.MkdirTemp("", "repogo-worktree-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	path, err := run(ctx, source, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return err
	}
	data, err := os.ReadFile(strings.TrimSuffix(path, "\n"))
	if err != nil {
		return err
	}
	index := filepath.Join(tmp, "index")
	if err := os.WriteFile(index, data, 0o600); err != nil {
		return err
	}
	if _, err := runWithIndex(ctx, source, worktreeTimeout, "", index, "add", "--intent-to-add", "--all", "--", "."); err != nil {
		return err
	}
	patch := filepath.Join(tmp, "changes.patch")
	if _, err := runWithIndex(ctx, source, worktreeTimeout, "", index, "diff", "--binary", "--no-ext-diff",
		"--no-textconv", "--no-renames", "--ignore-submodules=all", "--src-prefix=a/", "--dst-prefix=b/",
		"--output="+patch, "HEAD", "--"); err != nil {
		return err
	}
	info, err := os.Stat(patch)
	if err != nil || info.Size() == 0 {
		return err
	}
	if _, err := runTimeout(ctx, target, worktreeTimeout, "apply", "--whitespace=nowarn", "--", patch); err != nil {
		return fmt.Errorf("%w (%w)", errChangesDiffer, err)
	}
	return nil
}
