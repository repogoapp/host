// Package files reads and writes the user's project files. Every path is
// contained to a root the host already knows about: pairing authorizes a
// device, it does not grant an unrestricted write to `~/.zshrc`.
package files

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/errkind"
)

const (
	// MaxFileBytes bounds a read: room for a phone photo, which the Files tab
	// saves and must show again. Far past this is a build artifact or a database.
	// Base64 of it still fits jsonrpc.MaxMessageBytes.
	MaxFileBytes = 4 << 20

	// MaxRangeBytes bounds one ReadRange piece, sized like a whole read so
	// base64 of it fits a message too.
	MaxRangeBytes = MaxFileBytes

	// MaxEntries bounds one directory listing. `node_modules` has tens of
	// thousands of entries and nobody scrolls them.
	MaxEntries = 2000
)

var (
	ErrOutsideRoots = errkind.New(errkind.Denied, "files: path is outside every known project")
	ErrNotFound     = errkind.New(errkind.NotFound, "files: no such file or directory")
	ErrTooLarge     = errkind.New(errkind.Invalid, "files: file is larger than the read limit")
	ErrIsDirectory  = errkind.New(errkind.Invalid, "files: path is a directory")
	ErrNoRoots      = errkind.New(errkind.Denied, "files: this host has no known projects yet")
)

// Roots is where the allowed directories come from. Host state, never a
// parameter: a caller that can name its own root has no restriction at all.
type Roots interface {
	Roots() ([]string, error)
}

// Finder is Roots that can answer for one path without listing them all.
type Finder interface {
	// Find returns the first of dirs that is a root, "" when none is.
	Find(dirs []string) (string, error)
}

// StaticRoots is a fixed set of roots.
type StaticRoots []string

func (r StaticRoots) Roots() ([]string, error) { return r, nil }

// Picker keeps a folder the user picked as a root, most recent first.
type Picker interface {
	Pick(path string, at time.Time) error
}

// FolderMaker makes a new top-level project, which no root contains.
type FolderMaker interface {
	NewFolder(name string) (string, error)
}

// Container is the path guard every family that touches a project shares.
type Container interface {
	Contain(path string) (string, error)
}

// Union serves the roots of several sources, in order, without duplicates. A
// source that fails is skipped: losing the chat cache should cost its
// projects, not every project.
func Union(sources ...Roots) Roots { return union(sources) }

type union []Roots

func (u union) Roots() ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, source := range u {
		if source == nil {
			continue
		}
		roots, err := source.Roots()
		if err != nil {
			continue
		}
		for _, root := range roots {
			if root == "" || seen[root] {
				continue
			}
			seen[root] = true
			out = append(out, root)
		}
	}
	return out, nil
}

// Find asks each source that can be asked. One that can't, or that fails, only
// costs the caller the full list.
func (u union) Find(dirs []string) (string, error) {
	for _, source := range u {
		if finder, ok := source.(Finder); ok {
			if root, err := finder.Find(dirs); err == nil && root != "" {
				return root, nil
			}
		}
	}
	return "", nil
}

type Entry struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	Dir     bool   `json:"dir"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"mod_time"`
}

type File struct {
	Path    string `json:"path"`
	Content []byte `json:"content" wire:"array"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"mod_time"`

	// Binary means the content is not text. The caller gets the bytes anyway —
	// it may be an image — but must not try to render them in an editor.
	Binary bool `json:"binary"`
}

// Config is what a Service serves. Picks and Folders are used only by
// NewProject and AddProject.
type Config struct {
	Roots Roots

	// Home is where the folder picker browses outside the roots; empty, it
	// cannot. See browse.go.
	Home string
	// Drives answers the drives plugged in (MountedDrives); the folder picker
	// lists each at the top of home and browses it as it does home.
	Drives func() []string

	Picks   Picker
	Folders FolderMaker
	// Projects is where new projects go. It and home hold every project, so
	// neither is ever deleted as one.
	Projects string
	// Trash is where deleted files and projects go; empty deletes them for good.
	Trash string

	// ReadOnly is host state Read, and nothing else, reaches: the files sent
	// with a prompt live outside every project, and the phone draws them back.
	ReadOnly []ReadOnlyDir
	// Temp is the temp folders (TempDirs) a device may read an image or video
	// from, as one an agent saved to /tmp and linked in a reply. Nothing else
	// there reads: temp folders hold other programs' tokens and sockets too.
	Temp []string
}

// ReadOnlyDir is a directory a phone may see but not change, with its own read limit.
// List lets it list and search the folders too, as the plugins' Files tab does.
type ReadOnlyDir struct {
	Path     string
	MaxBytes int64
	List     bool
}

type Service struct {
	cfg Config
}

func New(c Config) *Service { return &Service{cfg: c} }

// Projects lists the roots this host will serve, so a client can offer them
// rather than guessing at paths it is not allowed to reach.
func (s *Service) Projects() ([]Entry, error) {
	roots, err := s.resolvedRoots()
	if err != nil {
		return nil, err
	}
	out := make([]Entry, 0, len(roots))
	for _, root := range roots {
		info, err := os.Stat(root)
		if err != nil {
			// A project whose folder was moved or deleted since its last chat.
			// Skipped rather than failing the list: the others are still valid.
			continue
		}
		out = append(out, Entry{
			Name: filepath.Base(root), Path: root, Dir: true,
			ModTime: info.ModTime().UnixMilli(),
		})
	}
	// Deliberately NOT re-sorted: Roots arrives in recency order, which is the
	// only useful ordering for a list this long.
	return out, nil
}

// Contain resolves a path and proves it lives inside a known project. Exported
// so every family shares one containment implementation.
func (s *Service) Contain(path string) (string, error) { return s.contain(path, false) }

// ContainRead is Contain widened to the read-only directories, for what a
// device may read or watch but not change.
func (s *Service) ContainRead(path string) (string, error) {
	full, _, _, err := s.containRead(path)
	return full, err
}

// expand makes `~` and `~/…` the home folder, so a device can name what is
// under it, such as the environment's own plugins, without knowing where home is.
func (s *Service) expand(path string) string {
	if s.cfg.Home == "" {
		return path
	}
	if path == "~" {
		return s.cfg.Home
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(s.cfg.Home, path[2:])
	}
	return path
}

func (s *Service) List(path string) ([]Entry, error) {
	root, dir, err := s.directory(path, Scope{})
	if err != nil {
		return nil, err
	}
	defer root.Close()
	items, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return nil, wrap(err)
	}

	out := make([]Entry, 0, min(len(items), MaxEntries))
	for _, item := range items {
		if len(out) >= MaxEntries {
			break
		}
		// Not item.Info: on Go 1.25 a nested root's entries stat "./name" and fail.
		info, err := root.Lstat(item.Name())
		if err != nil {
			continue // vanished between the read and the stat; not worth failing over
		}
		out = append(out, Entry{
			Name: item.Name(), Path: filepath.Join(dir, item.Name()),
			Dir: item.IsDir(), Size: info.Size(), ModTime: info.ModTime().UnixMilli(),
		})
	}
	// Directories first, then by name — the order a file tree is read in.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

func (s *Service) Read(path string) (File, error) {
	file, _, err := s.read(path, Scope{}, 0)
	return file, err
}

func (s *Service) read(path string, scope Scope, modTime int64) (File, bool, error) {
	p, f, info, err := s.openRegular(path, scope)
	if err != nil {
		return File{}, false, err
	}
	defer p.root.Close()
	defer f.Close()
	file := File{Path: p.full, Size: info.Size(), ModTime: info.ModTime().UnixMilli()}
	if modTime != 0 && file.ModTime == modTime {
		return file, false, nil
	}
	if info.Size() > p.limit {
		return File{}, false, ErrTooLarge
	}
	content, err := io.ReadAll(io.LimitReader(f, p.limit+1))
	if err != nil {
		return File{}, false, wrap(err)
	}
	if int64(len(content)) > p.limit {
		return File{}, false, ErrTooLarge
	}
	file.Content, file.Binary = content, isBinary(content)
	return file, true, nil
}

// ReadRange reads up to length bytes of path from offset, at most
// MaxRangeBytes, for a file past Read's limit: a video plays and a large file
// downloads piece by piece. Size and ModTime are the whole file's, so a caller
// notices one that changed between pieces; past the end, Content is empty.
func (s *Service) ReadRange(path string, scope Scope, offset, length int64) (File, error) {
	if offset < 0 || length <= 0 {
		return File{}, fmt.Errorf("%w: offset %d, length %d", ErrInvalidOperation, offset, length)
	}
	p, f, info, err := s.openRegular(path, scope)
	if err != nil {
		return File{}, err
	}
	defer p.root.Close()
	defer f.Close()
	file := File{Path: p.full, Size: info.Size(), ModTime: info.ModTime().UnixMilli()}
	if offset >= file.Size {
		return file, nil
	}
	content := make([]byte, min(length, MaxRangeBytes, file.Size-offset))
	n, err := f.ReadAt(content, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return File{}, wrap(err)
	}
	file.Content = content[:n]
	return file, nil
}

// openRegular opens path for reading, refusing a folder or anything but a
// regular file. The caller closes both the file and p.root.
func (s *Service) openRegular(path string, scope Scope) (rootedPath, *os.File, os.FileInfo, error) {
	p, err := s.filePath(path, scope, accessRead)
	if err != nil {
		return rootedPath{}, nil, nil, err
	}
	// Resolution already followed the final link; a replacement must not redirect the read.
	f, err := p.open()
	if err != nil {
		p.root.Close()
		return rootedPath{}, nil, nil, wrap(err)
	}
	info, err := f.Stat()
	switch {
	case err != nil:
		err = wrap(err)
	case info.IsDir():
		err = fmt.Errorf("%w: %s", ErrIsDirectory, path)
	case !info.Mode().IsRegular():
		err = fmt.Errorf("%w: not a regular file", ErrInvalidOperation)
	}
	if err != nil {
		f.Close()
		p.root.Close()
		return rootedPath{}, nil, nil, err
	}
	return p, f, info, nil
}

// Write replaces a file's contents through a temp file and rename, so a running
// agent never sees a half-written file. The parent must already exist.
func (s *Service) Write(path string, content []byte) (File, error) {
	return s.write(path, content, WriteOptions{})
}

// Create is Write for a file that must not exist yet: the temp file is linked
// into place, which fails rather than replace a file that appeared meanwhile.
func (s *Service) Create(path string, content []byte) (File, error) {
	return s.write(path, content, WriteOptions{Create: true})
}

func (s *Service) write(path string, content []byte, opts WriteOptions) (File, error) {
	create := opts.Create
	// A scoped caller is held to the read limit too; the Files tab is not,
	// since it uploads what the user picked.
	if opts.Scope.narrows() && len(content) > MaxFileBytes {
		return File{}, fmt.Errorf("%w: %d bytes", ErrTooLarge, len(content))
	}
	p, err := s.filePath(path, opts.Scope, accessWrite)
	if err != nil {
		return File{}, err
	}
	defer p.root.Close()
	info, err := p.root.Lstat(p.name)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return File{}, wrap(err)
	}
	mode := os.FileMode(0o644)
	if err == nil {
		if create {
			return File{}, fmt.Errorf("%w: %s already exists", ErrInvalidOperation, path)
		}
		if info.IsDir() {
			return File{}, fmt.Errorf("%w: %s", ErrIsDirectory, path)
		}
		if !info.Mode().IsRegular() {
			return File{}, fmt.Errorf("%w: not a regular file", ErrInvalidOperation)
		}
		mode = info.Mode().Perm()
	}

	// Both names stay relative to the pinned parent even if its path is replaced.
	tmpName := ".repogo-" + rand.Text()
	tmp, err := p.root.OpenFile(tmpName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return File{}, wrap(err)
	}
	defer p.root.Remove(tmpName)
	defer tmp.Close()
	if _, err := tmp.Write(content); err != nil {
		return File{}, wrap(err)
	}
	if err := tmp.Chmod(mode); err != nil {
		return File{}, wrap(err)
	}
	info, err = tmp.Stat()
	if err != nil {
		return File{}, wrap(err)
	}
	if err := tmp.Close(); err != nil {
		return File{}, wrap(err)
	}
	// A stale editor must not overwrite a newer save.
	if !create && opts.ModTime != 0 {
		current, err := p.root.Lstat(p.name)
		if err != nil || !current.Mode().IsRegular() || current.ModTime().UnixMilli() != opts.ModTime {
			return File{}, fmt.Errorf("%w: %s", ErrChanged, path)
		}
	}
	if create {
		if err := p.root.Link(tmpName, p.name); err != nil {
			if errors.Is(err, fs.ErrExist) {
				return File{}, fmt.Errorf("%w: %s already exists", ErrInvalidOperation, path)
			}
			return File{}, wrap(err)
		}
	} else if err := p.root.Rename(tmpName, p.name); err != nil {
		return File{}, wrap(err)
	}
	return File{Path: p.full, Size: info.Size(), ModTime: info.ModTime().UnixMilli()}, nil
}

// contain resolves symlinks before the check, so `project/link` pointing at
// `~/.ssh` fails. With `allowMissing` the deepest existing ancestor is
// resolved instead.
func (s *Service) contain(path string, allowMissing bool) (string, error) {
	full, _, err := s.locate(path, allowMissing)
	return full, err
}

// locate resolves path and the root holding it. Most paths are under a root
// spelled as it resolves, which a Finder answers at once; a symlinked root, or
// a path outside them all, takes the whole list.
func (s *Service) locate(path string, allowMissing bool) (string, string, error) {
	if finder, ok := s.cfg.Roots.(Finder); ok && filepath.IsAbs(path) {
		if full, err := resolveExisting(filepath.Clean(path), allowMissing); err == nil {
			if root, err := finder.Find(ancestors(full)); err == nil && root != "" {
				// Resolved again: a missing folder, or one now a symlink, is no root.
				if real, err := filepath.EvalSymlinks(root); err == nil && real == root {
					return full, root, nil
				}
			}
		}
	}
	roots, err := s.resolvedRoots()
	if err != nil {
		return "", "", err
	}
	return resolveIn(roots, path, allowMissing)
}

// ancestors is path and every folder above it.
func ancestors(path string) []string {
	out := []string{path}
	for parent := filepath.Dir(path); parent != path; parent = filepath.Dir(path) {
		out = append(out, parent)
		path = parent
	}
	return out
}

// containIn is contain against roots already resolved, for a call that
// contains more than one path.
func containIn(roots []string, path string, allowMissing bool) (string, error) {
	full, _, err := resolveIn(roots, path, allowMissing)
	return full, err
}

func resolveIn(roots []string, path string, allowMissing bool) (string, string, error) {
	if path == "" {
		return "", "", fmt.Errorf("%w: empty path", ErrOutsideRoots)
	}
	if len(roots) == 0 {
		return "", "", ErrNoRoots
	}

	clean := filepath.Clean(path)
	if !filepath.IsAbs(clean) {
		return "", "", fmt.Errorf("%w: %s is not an absolute path", ErrOutsideRoots, path)
	}

	resolved, err := resolveExisting(clean, allowMissing)
	if err != nil {
		return "", "", err
	}
	for _, root := range roots {
		if Within(root, resolved) {
			return resolved, root, nil
		}
	}
	return "", "", fmt.Errorf("%w: %s", ErrOutsideRoots, path)
}

// readOnlyDir finds the ReadOnly directory holding path, already resolved;
// list asks for one that may be listed.
func (s *Service) readOnlyDir(resolved string, list bool) (ReadOnlyDir, string, bool) {
	for _, dir := range s.cfg.ReadOnly {
		if dir.Path == "" || (list && !dir.List) {
			continue
		}
		if base := resolveDeepest(filepath.Clean(dir.Path)); Within(base, resolved) {
			return dir, base, true
		}
	}
	return ReadOnlyDir{}, "", false
}

// containList is where a folder may be listed: a project, or a ReadOnly
// directory marked List. Never home at large, as looseFile is one file.
func (s *Service) containList(path string) (string, string, error) {
	path = s.expand(path)
	if clean := filepath.Clean(path); path != "" && filepath.IsAbs(clean) {
		resolved := resolveDeepest(clean)
		if _, base, ok := s.readOnlyDir(resolved, true); ok {
			if _, err := os.Lstat(resolved); err != nil {
				return "", "", fmt.Errorf("%w: %s", ErrNotFound, path)
			}
			return resolved, base, nil
		}
	}
	return s.locate(path, true)
}

// containRead is contain widened by the ReadOnly directories, checked first so
// a host with no projects still shows what it was sent, and then by one file
// under home or one image or video in a temp folder (looseFile). Symlinks resolve before
// the check, so a link in there to `~/.ssh` falls through and is refused.
func (s *Service) containRead(path string) (string, string, int64, error) {
	path = s.expand(path)
	if clean := filepath.Clean(path); path != "" && filepath.IsAbs(clean) {
		resolved := resolveDeepest(clean)
		if dir, base, ok := s.readOnlyDir(resolved, false); ok {
			// Missing under the directory is not found, whether or not the directory is.
			if _, err := os.Lstat(resolved); err != nil {
				return "", "", 0, fmt.Errorf("%w: %s", ErrNotFound, path)
			}
			return resolved, base, dir.MaxBytes, nil
		}
	}
	full, base, err := s.locate(path, false)
	if err == nil {
		return full, base, MaxFileBytes, nil
	}
	if !errors.Is(err, ErrOutsideRoots) && !errors.Is(err, ErrNoRoots) {
		return "", "", 0, err
	}
	if full, home, ok := looseFile(s.cfg.Home, path); ok {
		return full, home, MaxFileBytes, nil
	}
	if IsMedia(path) {
		for _, temp := range s.cfg.Temp {
			if full, dir, ok := looseFile(temp, path); ok {
				return full, dir, MaxFileBytes, nil
			}
		}
	}
	return "", "", 0, err
}

// looseFile lets a device read one file under dir outside every project: any
// file under home, such as an image an agent made in a scratch folder and
// linked from a card, and an image or video in a temp folder. Only a regular
// file, and none under a hidden folder (`~/.ssh`, `~/.aws`): keys and settings
// live there. Listing and writing stay inside the projects.
func looseFile(dir, path string) (string, string, bool) {
	if dir == "" || path == "" || !filepath.IsAbs(filepath.Clean(path)) {
		return "", "", false
	}
	base, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", "", false
	}
	// Symlinks resolve first, so a visible link into `~/.ssh` is refused too.
	full, err := filepath.EvalSymlinks(filepath.Clean(path))
	if err != nil || full == base || !Within(base, full) {
		return "", "", false
	}
	rel, err := filepath.Rel(base, full)
	if err != nil {
		return "", "", false
	}
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if strings.HasPrefix(part, ".") {
			return "", "", false
		}
	}
	if info, err := os.Stat(full); err != nil || !info.Mode().IsRegular() {
		return "", "", false
	}
	return full, base, true
}

// The images and videos a chat draws inline, by extension.
var (
	imageExts = map[string]bool{
		".png": true, ".jpg": true, ".jpeg": true, ".gif": true, ".webp": true, ".heic": true, ".svg": true,
	}
	videoExts = map[string]bool{".mp4": true, ".mov": true, ".m4v": true, ".webm": true}
)

// IsMedia reports whether path names an image or video by its extension.
func IsMedia(path string) bool { return IsImage(path) || IsVideo(path) }

func IsImage(path string) bool { return imageExts[strings.ToLower(filepath.Ext(path))] }

func IsVideo(path string) bool { return videoExts[strings.ToLower(filepath.Ext(path))] }

// TempDirs is this machine's temp folders: $TMPDIR (macOS's per-user one) and,
// off Windows, /tmp, where agents and scripts drop screenshots.
func TempDirs() []string {
	dirs := []string{os.TempDir()}
	if runtime.GOOS != "windows" {
		dirs = append(dirs, "/tmp")
	}
	return dirs
}

// resolveDeepest follows symlinks on the deepest part of the path that exists
// and joins the rest back on, so a missing file still has a place, inside a
// root or outside it.
func resolveDeepest(path string) string {
	rest := ""
	for p := path; ; {
		if resolved, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return path
		}
		rest = filepath.Join(filepath.Base(p), rest)
		p = parent
	}
}

// resolveExisting follows symlinks on the deepest part of the path that exists.
func resolveExisting(path string, allowMissing bool) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", wrap(err)
	}
	if !allowMissing {
		return "", fmt.Errorf("%w: %s", ErrNotFound, path)
	}
	// A new file: the parent is what must be real and contained.
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", wrap(err)
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}

// Within reports whether path is root or inside it. String comparison only:
// both sides must already be resolved, which is the caller's job.
func Within(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	// `..` at the front of the relative path means it climbed out.
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func (s *Service) resolvedRoots() ([]string, error) {
	raw, err := s.cfg.Roots.Roots()
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(raw))
	for _, root := range raw {
		if root == "" {
			continue
		}
		// Roots are resolved too: comparing a resolved path against an
		// unresolved root fails for every user whose projects live under a
		// symlink, which on a Mac includes anything in /tmp.
		resolved, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		out = append(out, resolved)
	}
	return out, nil
}

// isBinary looks for a NUL in the first few KB, as editors and git do; the
// caller only wants to know whether rendering as text produces garbage.
func isBinary(content []byte) bool {
	head := content
	if len(head) > 8000 {
		head = head[:8000]
	}
	for _, b := range head {
		if b == 0 {
			return true
		}
	}
	return false
}

// wrap keeps the OS error readable while giving callers a sentinel to match on.
func wrap(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrNotFound, err)
	}
	return err
}
