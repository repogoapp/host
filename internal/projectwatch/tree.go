package projectwatch

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/repogoapp/host/internal/files"
	"github.com/repogoapp/host/internal/git"
)

// skipDirs churn on every build and hold nothing a diff shows. Other ignored
// files cost one git run, and the payload dedupe keeps that run off the wire.
var skipDirs = map[string]bool{
	"node_modules": true, "dist": true, ".next": true, ".cache": true, ".turbo": true,
	"coverage": true, ".swc": true, ".expo": true, "DerivedData": true,
}

// watchTree calls kick per change a diff or an editor would show: the file
// relative to the folder ("" for git's own state) and whether it was created or
// renamed. lost is called when the system dropped changes it cannot name.
// False where there is no tree watcher, and the caller polls instead.
func watchTree(path string, kick func(file string, created bool), lost func()) (stop func(), ok bool) {
	// path can be a folder inside its repository.
	top := cmp.Or(git.Root(path), path)
	root, gitdir := resolved(path), resolved(git.Dir(top))
	paths := []string{root}
	if !files.Within(root, gitdir) {
		paths = append(paths, gitdir)
	}
	// A linked worktree's branches are the repository's: a push or a fetch moves
	// them there, and nothing in the worktree's own folder.
	shared := ""
	if common := git.Common(top); common != git.Dir(top) {
		if refs := resolved(filepath.Join(common, "refs")); isDir(refs) {
			shared = refs
			paths = append(paths, shared)
		}
	}
	inShared := func(changed string) bool { return shared != "" && files.Within(shared, changed) }
	watched := func(dir string) bool { return dir == gitdir || inShared(dir) || relevant(root, gitdir, dir) }
	return watchEvents(paths, watched, func(changed string, created bool) {
		switch {
		case inShared(changed):
			kick("", created)
		case relevant(root, gitdir, changed):
			kick(worktreeFile(root, gitdir, changed), created)
		}
	}, lost)
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// Tree calls onPath with each path that changes under dirs, for a caller with
// its own idea of what matters, and lost when the system dropped some. Where
// the system watches folder by folder, only dirs' own entries are seen. False
// where there is no tree watcher.
func Tree(dirs []string, onPath func(path string), lost func()) (stop func(), ok bool) {
	return watchEvents(dirs, func(string) bool { return false }, func(path string, _ bool) { onPath(path) }, lost)
}

// worktreeFile is changed relative to root, or "" when it is git's own state
// or the checkout folder itself.
func worktreeFile(root, gitdir, changed string) string {
	if files.Within(gitdir, changed) {
		return ""
	}
	if file := rel(root, changed); file != "." {
		return file
	}
	return ""
}

// relevant keeps gitFiles and any worktree file outside skipDirs. Objects and
// logs move with those and add nothing.
func relevant(root, gitdir, path string) bool {
	if files.Within(gitdir, path) {
		first, _, _ := strings.Cut(rel(gitdir, path), "/")
		return slices.Contains(gitFiles, first)
	}
	if !files.Within(root, path) {
		return false
	}
	for _, part := range strings.Split(rel(root, path), "/") {
		if skipDirs[part] {
			return false
		}
	}
	return filepath.Base(path) != ".DS_Store"
}

// rel is path below dir, slash-separated; files.Within has already proved it is.
func rel(dir, path string) string {
	r, _ := filepath.Rel(dir, path)
	return filepath.ToSlash(r)
}

// resolved matches the real paths FSEvents reports, e.g. /private/var for /var.
func resolved(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}
