package git

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ChangeSet is the working tree's uncommitted edits against HEAD, totalled.
type ChangeSet struct {
	FilesChanged int `json:"files_changed"`
	Additions    int `json:"additions"`
	Deletions    int `json:"deletions"`
}

// Diff totals what is uncommitted in a project's folder, which may sit
// inside a larger checkout; nil for a plain folder.
func (s *Service) Diff(ctx context.Context, path string) (*ChangeSet, error) {
	dir, err := s.paths.Contain(path)
	if err != nil {
		return nil, err
	}
	// Says whether dir is in a repository even when HEAD has no commit yet.
	base := "HEAD"
	if out, err := Run(ctx, dir, "rev-parse", "--is-inside-work-tree", "HEAD", "--"); out == "" {
		return nil, nil
	} else if err != nil {
		if base, err = emptyTree(ctx, dir); err != nil {
			return nil, err
		}
	}
	stats, err := numstat(ctx, dir, base)
	if err != nil {
		return nil, err
	}
	untracked, err := untrackedFiles(ctx, dir)
	if err != nil {
		return nil, err
	}
	var set ChangeSet
	for _, change := range append(numstatFiles(stats), untracked...) {
		set.FilesChanged++
		set.Additions += change.Additions
		set.Deletions += change.Deletions
	}
	return &set, nil
}

// numstat is everything changed against base, staged and unstaged together,
// with paths relative to dir and only under it, as `ls-files` lists them.
func numstat(ctx context.Context, dir, base string) (string, error) {
	return run(ctx, dir, "diff", "--no-ext-diff", "--numstat", "-z", "--relative", base, "--")
}

// numstatFiles parses `--numstat -z`: "added\tremoved\tpath" records. A rename
// leaves the path empty and puts old and new in the next two records; the new
// one exists, so it is listed. Binary files report "-" for both counts.
func numstatFiles(stats string) []FileChange {
	var out []FileChange
	records := strings.Split(stats, "\x00")
	for i := 0; i < len(records); i++ {
		fields := strings.SplitN(records[i], "\t", 3)
		if len(fields) != 3 {
			continue
		}
		path := fields[2]
		if path == "" {
			if i+2 >= len(records) {
				break
			}
			path = records[i+2]
			i += 2
		}
		change := FileChange{Path: path}
		if fields[0] == "-" || fields[1] == "-" {
			change.Binary = true
		} else {
			change.Additions = atoi(fields[0])
			change.Deletions = atoi(fields[1])
		}
		out = append(out, change)
	}
	return out
}

func atoi(value string) int {
	n, _ := strconv.Atoi(value)
	return n
}

// diffBase is what the working tree is compared with: HEAD, or on an unborn
// branch an empty tree, so staged files still count.
func diffBase(ctx context.Context, dir string) (string, error) {
	if _, err := resolve(ctx, dir, "HEAD"); err == nil {
		return "HEAD", nil
	}
	return emptyTree(ctx, dir)
}

func emptyTree(ctx context.Context, dir string) (string, error) {
	empty, err := run(ctx, dir, "hash-object", "-w", "-t", "tree", "--stdin")
	return strings.TrimSpace(empty), err
}

// untrackedFiles lists what git is not tracking, every line as an addition. Read
// from disk rather than `git add -N`, which would mutate the user's index.
func untrackedFiles(ctx context.Context, dir string) ([]FileChange, error) {
	list, err := run(ctx, dir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	var out []FileChange
	for _, name := range strings.Split(list, "\x00") {
		if name == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lines, _ := countLines(filepath.Join(dir, name))
		out = append(out, FileChange{Path: name, Code: "??", Additions: lines})
	}
	return out, nil
}

// Files lists every file under path, relative to it: tracked, tracked in its
// submodules, and new. What git ignores is left out.
func (s *Service) Files(ctx context.Context, path string) ([]string, error) {
	dir, err := s.paths.Contain(path)
	if err != nil {
		return nil, err
	}
	// Two calls: git refuses --recurse-submodules with --others.
	tracked, err := run(ctx, dir, "ls-files", "--cached", "--recurse-submodules", "-z")
	if err != nil {
		return nil, err
	}
	untracked, err := run(ctx, dir, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, err
	}
	return strings.FieldsFunc(tracked+untracked, func(r rune) bool { return r == 0 }), nil
}

const devNull = "/dev/null"

// countLines is how many lines a new file adds. Streamed in chunks so a large
// generated file costs a buffer, not its size; a missing trailing newline still
// counts the last line, as a diff would.
func countLines(path string) (int, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return 0, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return 1, nil // A symlink adds its target name, not the target's contents.
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("git: cannot count non-file %s", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	buf := make([]byte, 32<<10)
	lines, seen := 0, false
	for {
		n, err := f.Read(buf)
		if bytes.IndexByte(buf[:n], 0) >= 0 {
			return 0, nil
		}
		for _, b := range buf[:n] {
			seen = true
			if b == '\n' {
				lines++
				seen = false
			}
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, err
		}
	}
	if seen {
		lines++
	}
	return lines, nil
}
