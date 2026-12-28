package apps

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/project"
	"github.com/repogoapp/host/internal/screens"
)

const (
	// codeSettles is how long an app's code must be quiet before it's read, and
	// codeAtMost how long an agent that never pauses can put that off.
	codeSettles = 1500 * time.Millisecond
	codeAtMost  = 10 * time.Second
	// codeEvery is how often it's read anyway, for what no watcher reports.
	codeEvery = 30 * time.Second
)

// notCode are folders builds and git write all the time.
var notCode = map[string]bool{".git": true, ".build": true, "build": true, "DerivedData": true, "node_modules": true, "Pods": true, ".gradle": true, ".kotlin": true, "xcuserdata": true}

// codeWatch keeps the known projects' apps and code current while someone watches.
type codeWatch struct {
	s       *Service
	folders []string
	unwatch func()

	mu           sync.Mutex
	first, last  time.Time // of the changes not read yet
	readAt       time.Time
	reading      bool
	seenProjects int
}

// look reads the code again when it has changed and settled, beside the caller.
func (w *codeWatch) look(ctx context.Context) {
	w.s.mu.Lock()
	projects := len(w.s.projects)
	w.s.mu.Unlock()
	w.mu.Lock()
	defer w.mu.Unlock()
	settled := !w.first.IsZero() && (time.Since(w.last) >= codeSettles || time.Since(w.first) >= codeAtMost)
	if w.reading || !settled && projects == w.seenProjects && time.Since(w.readAt) < codeEvery {
		return
	}
	w.reading, w.first, w.readAt, w.seenProjects = true, time.Time{}, time.Now(), projects
	go func() {
		folders := w.s.readCode(ctx)
		w.mu.Lock()
		defer w.mu.Unlock()
		w.reading = false
		if ctx.Err() == nil && !w.readAt.IsZero() {
			w.watchLocked(folders)
		}
	}()
}

func (w *codeWatch) watchLocked(folders []string) {
	if slices.Equal(folders, w.folders) {
		return
	}
	if w.unwatch != nil {
		w.unwatch()
		w.unwatch = nil
	}
	w.folders = folders
	if len(folders) == 0 {
		return
	}
	changed := func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.last = time.Now()
		if w.first.IsZero() {
			w.first = w.last
		}
	}
	if stop, ok := w.s.d.WatchFolders(folders, func(path string) {
		if !slices.ContainsFunc(strings.Split(path, string(filepath.Separator)), func(part string) bool { return notCode[part] }) {
			changed()
		}
	}, changed); ok {
		w.unwatch = stop
	}
}

func (w *codeWatch) stop() {
	w.mu.Lock()
	unwatch := w.unwatch
	w.unwatch, w.folders, w.readAt = nil, nil, time.Time{}
	w.mu.Unlock()
	if unwatch != nil {
		unwatch()
	}
}

// readCode reads every known project's apps and hashes their code, and
// answers the folders it's in.
func (s *Service) readCode(ctx context.Context) []string {
	s.mu.Lock()
	known := maps.Clone(s.projects)
	s.mu.Unlock()
	projects, read, folders := map[string]source{}, map[string]code{}, []string{}
	for dir, was := range known {
		src := source{s.d.Apps(dir), s.d.Builds(dir), was.root}
		if src.root == "" {
			src.root = s.d.Root(ctx, dir)
		}
		projects[dir] = src
		for _, a := range src.apps {
			if len(idsOn([]project.App{a}, screens.PlatformIOS, platformWatch, screens.PlatformAndroid)) == 0 {
				continue
			}
			in := src.builds.CodeFolders(a)
			if _, done := read[codeKey(in)]; !done {
				read[codeKey(in)] = s.codeIn(ctx, in)
				folders = append(folders, in...)
			}
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	s.mu.Lock()
	for dir, src := range projects {
		s.projects[dir] = src
	}
	s.code = read
	s.mu.Unlock()
	s.poke()
	slices.Sort(folders)
	return slices.Compact(folders)
}

func codeKey(folders []string) string { return strings.Join(folders, "\n") }

// code is an app's code: one hash of its files, and when the last of them was
// written, in ms.
type code struct {
	hash     string
	editedAt int64
}

// codeIn is every file git would keep in folders, nothing when one can't be
// read, as outside git: part of the code would call a stale app current.
// Folders count by where they are from the first, so a clone elsewhere hashes the same.
func (s *Service) codeIn(ctx context.Context, folders []string) code {
	var parts []string
	edited := time.UnixMilli(0)
	for _, dir := range folders {
		from, err := filepath.Rel(folders[0], dir)
		if err != nil {
			return code{}
		}
		names, err := s.d.Files(ctx, dir)
		if err != nil || len(names) == 0 {
			return code{}
		}
		part := sha256.New()
		slices.Sort(names)
		for _, name := range slices.Compact(names) {
			// A file deleted but not yet committed has no hash, and so counts as gone.
			if file := s.files.read(filepath.Join(dir, name)); file.sum != "" {
				io.WriteString(part, name+"\x00"+file.sum+"\n")
				if file.mtime.After(edited) {
					edited = file.mtime
				}
			}
		}
		parts = append(parts, filepath.ToSlash(from)+"\x00"+hex.EncodeToString(part.Sum(nil)))
	}
	slices.Sort(parts)
	all := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return code{hex.EncodeToString(all[:])[:16], edited.UnixMilli()}
}

// hashes keeps each file's hash until the file changes.
type hashes struct{ seen sync.Map } // path to fileHash

type fileHash struct {
	size  int64
	mtime time.Time
	sum   string
}

// of is a file's hash, "" when it can't be read.
func (h *hashes) of(path string) string { return h.read(path).sum }

// read is a file's hash and what it was taken of, empty when it can't be read.
// A link's is of where it points.
func (h *hashes) read(path string) fileHash {
	if path == "" {
		return fileHash{}
	}
	info, err := os.Lstat(path)
	if err != nil || info.IsDir() {
		return fileHash{}
	}
	if v, ok := h.seen.Load(path); ok && v.(fileHash).size == info.Size() && v.(fileHash).mtime.Equal(info.ModTime()) {
		return v.(fileHash)
	}
	sum := sha256.New()
	if info.Mode()&os.ModeSymlink != 0 {
		to, _ := os.Readlink(path)
		io.WriteString(sum, to)
	} else {
		f, err := os.Open(path)
		if err != nil {
			return fileHash{}
		}
		defer f.Close()
		if _, err := io.Copy(sum, f); err != nil {
			return fileHash{}
		}
	}
	out := fileHash{info.Size(), info.ModTime(), hex.EncodeToString(sum.Sum(nil))[:16]}
	h.seen.Store(path, out)
	return out
}
