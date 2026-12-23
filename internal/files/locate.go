package files

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// MaxLocatePaths bounds one Locate: the files one page of a chat links.
const MaxLocatePaths = 100

// Located is where one path written in a chat leads. Not found, only Found is
// set. Width and Height are an image's or video's in pixels as it is drawn,
// turned by its rotation, and 0 for anything else or a format it can't read.
type Located struct {
	Found   bool   `json:"found"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"mod_time"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
}

// Lister names every file under a folder, relative to it, with slashes.
type Lister func(ctx context.Context, dir string) ([]string, error)

// Locate finds the files paths name, answered in their order. Each is absolute,
// under `~/`, or relative to project. One that isn't there is looked for in the
// project by the end of its path, since an agent that ran `cd apps/web` writes
// `src/a.ts` for `apps/web/src/a.ts`; it is found only when one file matches.
// list names the project's files; where it fails (no git), the folder is walked.
func (s *Service) Locate(ctx context.Context, project string, paths []string, list Lister) ([]Located, error) {
	if len(paths) > MaxLocatePaths {
		return nil, fmt.Errorf("%w: %d paths, at most %d", ErrInvalidOperation, len(paths), MaxLocatePaths)
	}
	project = filepath.Clean(s.expand(project))
	root, dir, err := s.directory(project, Scope{})
	if err != nil {
		return nil, err
	}
	defer root.Close()

	out := make([]Located, len(paths))
	missing := map[string][]int{} // the end of a path to look for, and who asked
	for i, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if path == "" {
			continue
		}
		full := s.expand(path)
		if !filepath.IsAbs(full) {
			full = filepath.Join(project, full)
		}
		found, err := s.inspect(full)
		if err == nil {
			out[i] = found
			continue
		}
		if !errors.Is(err, ErrNotFound) {
			continue
		}
		if rel, ok := relativeTo(filepath.Clean(full), project, dir); ok {
			missing[rel] = append(missing[rel], i)
		}
	}
	if len(missing) == 0 {
		return out, nil
	}

	names, err := list(ctx, dir)
	if err != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		names = walkNames(ctx, root)
	}
	for rel, asked := range missing {
		found, ok := s.onlyMatch(dir, names, rel)
		if !ok {
			continue
		}
		for _, i := range asked {
			out[i] = found
		}
	}
	return out, ctx.Err()
}

// relativeTo is path under the first of dirs holding it, with slashes.
func relativeTo(path string, dirs ...string) (string, bool) {
	for _, dir := range dirs {
		if path != dir && Within(dir, path) {
			rel, err := filepath.Rel(dir, path)
			return filepath.ToSlash(rel), err == nil
		}
	}
	return "", false
}

// onlyMatch is the one readable file in names whose path ends with rel. A name
// git still lists after its file was deleted doesn't count.
func (s *Service) onlyMatch(dir string, names []string, rel string) (Located, bool) {
	var match Located
	for _, name := range names {
		if !strings.HasSuffix(name, "/"+rel) {
			continue
		}
		found, err := s.inspect(filepath.Join(dir, filepath.FromSlash(name)))
		// An unmerged file is listed once per side, so the same path isn't a second match.
		if err != nil || found.Path == match.Path {
			continue
		}
		if match.Found {
			return Located{}, false
		}
		match = found
	}
	return match, match.Found
}

// inspect is a file's details without its content, held to what Read may open.
func (s *Service) inspect(path string) (Located, error) {
	p, f, info, err := s.openRegular(path, Scope{})
	if err != nil {
		return Located{}, err
	}
	defer p.root.Close()
	defer f.Close()
	width, height := pixelSize(f, info.Size())
	return Located{
		Found: true, Path: p.full, Size: info.Size(), ModTime: info.ModTime().UnixMilli(),
		Width: width, Height: height,
	}, nil
}

// walkNames lists a folder git doesn't, skipping what Search skips. Past
// Search's bound it answers nothing: a match may have a twin it never reached.
func walkNames(ctx context.Context, root *os.Root) []string {
	var names []string
	seen := 0
	err := fs.WalkDir(root.FS(), ".", func(name string, entry fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if seen++; seen > maxSearchEntries {
			return ErrTooLarge
		}
		if entry.IsDir() && skippedDirs[entry.Name()] {
			return fs.SkipDir
		}
		if entry.Type().IsRegular() {
			names = append(names, name)
		}
		return nil
	})
	if err != nil {
		return nil
	}
	return names
}
