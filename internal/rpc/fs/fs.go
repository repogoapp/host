// Package fs is the `fs.*` methods: browsing and editing the user's project
// files; containment lives in internal/files.
package fs

import (
	"context"
	"fmt"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/files"
	"github.com/repogoapp/host/internal/rpc"
)

// Watcher runs one watcher per folder for the devices holding it, pushing
// fs.changed and git.changed.
type Watcher interface {
	Watch(caller device.ID, paths []string, resync bool) error
	Stop(caller device.ID)
}

// Git names a project's files, for a path that doesn't lead to one.
type Git interface {
	Files(ctx context.Context, path string) ([]string, error)
}

type Deps struct {
	Files *files.Service
	Git   Git
	Watch Watcher
}

// WatchParams is the device's whole watch set, which also renews its lease.
// Active is the part the user has open; a phone serving its own projects warms
// those, and this host has no use for it.
type WatchParams struct {
	Paths  []string `json:"paths" wire:"array"`
	Active []string `json:"active" wire:"array"`
	// Resync resends every path's git state: the device relaunched and holds nothing.
	Resync bool `json:"resync,omitempty"`
}

type PathParams struct {
	Path string `json:"path"`
}

// ReadParams reads one file; Scope, when set, narrows what it may be.
type ReadParams struct {
	Path string `json:"path"`
	// ModTime, when set, is the mod_time last read: a file unchanged since
	// comes back Unchanged, without its content.
	ModTime int64 `json:"mod_time"`
	files.Scope
}

// ReadResult is the file, or with Unchanged set only its path, size and
// mod_time: the caller's copy is current.
type ReadResult struct {
	files.File
	Unchanged bool `json:"unchanged"`
}

// ReadRangeParams reads Length bytes of a file from Offset, at most
// files.MaxRangeBytes: a file past fs.read's limit, in pieces.
type ReadRangeParams struct {
	Path   string `json:"path"`
	Offset int64  `json:"offset"`
	Length int64  `json:"length"`
	files.Scope
}

// ReadRangeResult is one piece, empty past the end. Size and ModTime are the
// whole file's: a ModTime that changes between pieces means the file did.
type ReadRangeResult struct {
	Path    string `json:"path"`
	Offset  int64  `json:"offset"`
	Content []byte `json:"content" wire:"array"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"mod_time"`
}

// LocateParams finds the files a chat's links and images name: absolute, under
// `~/`, or relative to Project, at most files.MaxLocatePaths of them.
type LocateParams struct {
	Project string   `json:"project"`
	Paths   []string `json:"paths" wire:"array"`
}

// LocateResult answers each path in the order asked.
type LocateResult struct {
	Files []files.Located `json:"files" wire:"array"`
}

// ListParams lists one folder: inside a root all of it, and past the roots
// the pickers' names under home, starting there when path is empty.
type ListParams struct {
	Path string `json:"path"`

	// DirsOnly is the folder picker: folders alone.
	DirsOnly bool `json:"dirs_only"`
	// Hidden is the env source picker: past the roots, dot entries and
	// ~/Library too, since every .env is a dotfile.
	Hidden bool `json:"hidden"`

	// Extensions lists every file under path with one of these extensions
	// (["md"], compared without case), each named by its path relative to
	// path, instead of path's own entries.
	Extensions []string `json:"extensions" wire:"array"`
	// Within, with Extensions, holds the listed folder to one project.
	Within string `json:"within"`
}

type ListResult struct {
	Path    string        `json:"path"`
	Entries []files.Entry `json:"entries" wire:"array"`

	// Truncated is an Extensions list cut short at the walk's bound.
	Truncated bool `json:"truncated"`
}

type WriteParams struct {
	Path    string `json:"path"`
	Content []byte `json:"content" wire:"array"`
	// Create fails rather than replace an existing file.
	Create bool `json:"create"`
	// ModTime, when set, is the mod_time last read: a file changed since is
	// refused rather than overwritten.
	ModTime int64 `json:"mod_time"`
	files.Scope
}

// WriteResult is the saved file's mod_time, which the caller's next read or
// write sends; the caller already holds what it wrote.
type WriteResult struct {
	ModTime int64 `json:"mod_time"`
}

// ReplaceParams swaps the one place Old appears for New.
type ReplaceParams struct {
	Path    string `json:"path"`
	Old     string `json:"old"`
	New     string `json:"new"`
	ModTime int64  `json:"mod_time"`
	files.Scope
}

type SearchParams struct {
	Path          string           `json:"path"`
	Query         string           `json:"query"`
	Mode          files.SearchMode `json:"mode"`
	Limit         int              `json:"limit"`
	CaseSensitive bool             `json:"case_sensitive"`
}

type RenameParams struct {
	Path    string `json:"path"`
	NewPath string `json:"new_path"`
}

func Register(r *rpc.Router, d Deps) {
	// Remote-reachable: the guard is root containment, not caller scope; past
	// the roots fs.list shows names under home, never contents.
	rpc.Add(r, "fs.list", d.list)
	// watch replaces the caller's watch set and renews its lease; unwatch drops it.
	rpc.Add(r, "fs.watch", d.watch)
	rpc.Add(r, "fs.unwatch", d.unwatch)
	rpc.Add(r, "fs.read", d.read)
	rpc.Add(r, "fs.read_range", d.readRange)
	rpc.Add(r, "fs.locate", d.locate)
	rpc.Add(r, "fs.write", d.write)
	rpc.Add(r, "fs.replace", d.replace)
	rpc.Add(r, "fs.search", d.search)
	rpc.Add(r, "fs.delete", d.delete)
	rpc.Add(r, "fs.rename", d.rename)
	rpc.Add(r, "fs.mkdir", d.mkdir)
}

func (d Deps) list(_ context.Context, _ rpc.Caller, a ListParams) (ListResult, error) {
	if len(a.Extensions) > 0 {
		if a.DirsOnly {
			return ListResult{}, fmt.Errorf("%w: extensions lists files, dirs_only folders", files.ErrInvalidOperation)
		}
		entries, truncated, err := d.Files.ListFiles(a.Path, a.Extensions, a.Within)
		return ListResult{Path: a.Path, Entries: entries, Truncated: truncated}, err
	}
	dir, entries, err := d.Files.Browse(a.Path, files.BrowseOptions{DirsOnly: a.DirsOnly, Hidden: a.Hidden})
	return ListResult{Path: dir, Entries: entries}, err
}

func (d Deps) read(_ context.Context, _ rpc.Caller, a ReadParams) (ReadResult, error) {
	file, changed, err := d.Files.ReadChanged(a.Path, a.Scope, a.ModTime)
	return ReadResult{File: file, Unchanged: err == nil && !changed}, err
}

func (d Deps) readRange(_ context.Context, _ rpc.Caller, a ReadRangeParams) (ReadRangeResult, error) {
	file, err := d.Files.ReadRange(a.Path, a.Scope, a.Offset, a.Length)
	return ReadRangeResult{Path: file.Path, Offset: a.Offset, Content: file.Content, Size: file.Size, ModTime: file.ModTime}, err
}

func (d Deps) locate(ctx context.Context, _ rpc.Caller, a LocateParams) (LocateResult, error) {
	found, err := d.Files.Locate(ctx, a.Project, a.Paths, d.Git.Files)
	return LocateResult{Files: found}, err
}

func (d Deps) write(_ context.Context, _ rpc.Caller, a WriteParams) (WriteResult, error) {
	file, err := d.Files.WriteWith(a.Path, a.Content, files.WriteOptions{Create: a.Create, ModTime: a.ModTime, Scope: a.Scope})
	return WriteResult{ModTime: file.ModTime}, err
}

func (d Deps) replace(_ context.Context, _ rpc.Caller, a ReplaceParams) (WriteResult, error) {
	file, err := d.Files.Replace(a.Path, a.Old, a.New, files.WriteOptions{ModTime: a.ModTime, Scope: a.Scope})
	return WriteResult{ModTime: file.ModTime}, err
}

func (d Deps) search(_ context.Context, _ rpc.Caller, a SearchParams) (files.SearchResult, error) {
	return d.Files.Search(a.Path, a.Query, a.Mode, a.Limit, a.CaseSensitive)
}

func (d Deps) delete(_ context.Context, _ rpc.Caller, a PathParams) (rpc.Ack, error) {
	return rpc.OK, d.Files.Delete(a.Path)
}

func (d Deps) rename(_ context.Context, _ rpc.Caller, a RenameParams) (rpc.Ack, error) {
	return rpc.OK, d.Files.Rename(a.Path, a.NewPath)
}

func (d Deps) mkdir(_ context.Context, _ rpc.Caller, a PathParams) (rpc.Ack, error) {
	return rpc.OK, d.Files.Mkdir(a.Path)
}

func (d Deps) watch(_ context.Context, c rpc.Caller, a WatchParams) (rpc.Ack, error) {
	return rpc.OK, d.Watch.Watch(c.Device, a.Paths, a.Resync)
}

func (d Deps) unwatch(_ context.Context, c rpc.Caller, _ rpc.None) (rpc.Ack, error) {
	d.Watch.Stop(c.Device)
	return rpc.OK, nil
}
