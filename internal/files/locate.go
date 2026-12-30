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

// LocateParams finds the files a chat's links and images name: absolute, under
// `~/`, or relative to Path, the project's folder; at most
// MaxLocatePaths of them.
type LocateParams struct {
	Path  string   `json:"path"`
	Files []string `json:"files" wire:"array"`
}

// LocateResult answers each file in the order asked.
type LocateResult struct {
	Files []Located `json:"files" wire:"array"`
}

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

// Locate finds the requested files, answered in their order. Each is absolute,
// under `~/`, or relative to the project. One that isn't there is looked for in the
// project by the end of its path, since an agent that ran `cd apps/web` writes
// `src/a.ts` for `apps/web/src/a.ts`; it is found only when one file matches.
// list names the project's files; where it fails (no git), the folder is walked.
func (s *Service) Locate(ctx context.Context, a LocateParams, list Lister) (LocateResult, error) {
	if len(a.Files) > MaxLocatePaths {
		return LocateResult{}, fmt.Errorf("%w: %d files, at most %d", ErrInvalidOperation, len(a.Files), MaxLocatePaths)
	}
	project := filepath.Clean(s.expand(a.Path))
	root, dir, err := s.directory(project, Scope{})
	if err != nil {
		return LocateResult{}, err
	}
	defer root.Close()

	out := LocateResult{Files: make([]Located, len(a.Files))}
	missing := map[string][]int{} // the end of a path to look for, and who asked
	for i, path := range a.Files {
		if err := ctx.Err(); err != nil {
			return LocateResult{}, err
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
			out.Files[i] = found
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
			return LocateResult{}, err
		}
		names = walkNames(ctx, root)
	}
	for rel, asked := range missing {
		found, ok := s.onlyMatch(dir, names, rel)
		if !ok {
			continue
		}
		for _, i := range asked {
			out.Files[i] = found
		}
	}
	return out, ctx.Err()
}

// LocateExact is Locate for paths the host read itself: any number of them, the
// project there or not, and none looked for anywhere but where it was written.
func (s *Service) LocateExact(ctx context.Context, project string, paths []string) ([]Located, error) {
	project = s.expand(project)
	out := make([]Located, len(paths))
	for i, path := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		full := s.expand(path)
		if !filepath.IsAbs(full) {
			full = filepath.Join(project, full)
		}
		// A missing file is dropped here: inspect would resolve every root for it.
		if _, err := os.Stat(full); err != nil {
			continue
		}
		// One that can't be read is left as not found.
		out[i], _ = s.inspect(full)
	}
	return out, nil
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
