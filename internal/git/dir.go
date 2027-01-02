package git

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// These read `.git` off the disk without running git: they sit on paths that
// run for every file event or every turn.

// Root is the nearest folder at or above dir holding `.git`, or "" outside git.
func Root(dir string) string {
	dir = filepath.Clean(dir)
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

// Dir is where a checkout's metadata lives: a linked worktree's `.git` is a
// file holding `gitdir: <path>`.
func Dir(checkout string) string {
	dotGit := filepath.Join(checkout, ".git")
	info, err := os.Stat(dotGit)
	if err != nil || info.IsDir() {
		return dotGit
	}
	raw, err := os.ReadFile(dotGit)
	if err != nil {
		return dotGit
	}
	pointer, ok := strings.CutPrefix(strings.TrimSpace(string(raw)), "gitdir:")
	pointer = strings.TrimSpace(pointer)
	if !ok || pointer == "" {
		return dotGit
	}
	if !filepath.IsAbs(pointer) {
		pointer = filepath.Join(checkout, pointer)
	}
	return filepath.Clean(pointer)
}

// Common is where a repository keeps what all its checkouts share, such as its
// branches: Dir, unless checkout is a linked worktree, whose own metadata names it.
func Common(checkout string) string {
	dir := Dir(checkout)
	raw, err := os.ReadFile(filepath.Join(dir, "commondir"))
	if err != nil {
		return dir
	}
	common := filepath.FromSlash(strings.TrimSpace(string(raw)))
	if !filepath.IsAbs(common) {
		common = filepath.Join(dir, common)
	}
	return filepath.Clean(common)
}

// MainCheckout is the clone a linked worktree belongs to; any other checkout,
// and a worktree of a bare repository, is its own.
func MainCheckout(checkout string) string {
	if common := Common(checkout); common != Dir(checkout) {
		if main := checkoutOf(common); main != "" {
			return main
		}
	}
	return checkout
}

// checkoutOf is the folder whose metadata is gitdir, or "" for a bare
// repository. A submodule's is kept in its parent's `.git`, and names the folder.
func checkoutOf(gitdir string) string {
	if bare(gitdir) {
		return ""
	}
	if filepath.Base(gitdir) == ".git" {
		return filepath.Dir(gitdir)
	}
	folder := filepath.FromSlash(coreSetting(gitdir, "worktree"))
	if folder == "" || filepath.IsAbs(folder) {
		return folder
	}
	return filepath.Join(gitdir, folder)
}

// bare is whether gitdir has no checkout of its own, even when it is named
// `.git` with its worktrees beside it. Never true of a linked worktree's.
func bare(gitdir string) bool { return strings.EqualFold(coreSetting(gitdir, "bare"), "true") }

// coreSetting is a [core] setting in gitdir's own config, as git writes it.
func coreSetting(gitdir, key string) string {
	for _, name := range []string{"config.worktree", "config"} {
		raw, err := os.ReadFile(filepath.Join(gitdir, name))
		if err != nil {
			continue
		}
		core := false
		for line := range strings.Lines(string(raw)) {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "[") {
				core = strings.EqualFold(line, "[core]")
				continue
			}
			found, value, ok := strings.Cut(line, "=")
			if !core || !ok || !strings.EqualFold(strings.TrimSpace(found), key) {
				continue
			}
			value = strings.TrimSpace(value)
			if unquoted, err := strconv.Unquote(value); err == nil {
				return unquoted
			}
			return value
		}
	}
	return ""
}
