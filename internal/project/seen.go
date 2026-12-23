package project

import (
	"os"
	"path/filepath"
	"sync"
	"time"
)

// seen remembers what Apps read under what would change it: a folder's
// listing under its mtime, which moves when an entry comes, goes or is
// renamed, and a file's parse under its mtime and size.
var seen sightings

type sightings struct{ dirs, files, icons sync.Map } // each by path

type entry struct {
	name string
	dir  bool
}

type seenDir struct {
	mtime   time.Time
	entries []entry
}

type seenFile struct {
	mtime  time.Time
	size   int64
	parsed any
}

type seenIcon struct {
	print, found string
	read         []string
}

// list is dir's entries, none when it can't be read.
func (s *sightings) list(dir string) []entry {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil
	}
	if v, ok := s.dirs.Load(dir); ok && v.(seenDir).mtime.Equal(info.ModTime()) {
		return v.(seenDir).entries
	}
	read, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	entries := make([]entry, len(read))
	for i, e := range read {
		entries[i] = entry{e.Name(), e.IsDir()}
	}
	s.dirs.Store(dir, seenDir{info.ModTime(), entries})
	return entries
}

// icon is the path of the conventional icon detect finds in dir, "" for none.
func (s *sightings) icon(dir string) string {
	if v, ok := s.icons.Load(dir); ok {
		if kept := v.(seenIcon); fingerprint(dir, kept.read) == kept.print {
			return kept.found
		}
	}
	found, read := detect(dir)
	if found != "" {
		found = filepath.Join(dir, filepath.FromSlash(found))
	}
	s.icons.Store(dir, seenIcon{fingerprint(dir, read), found, read})
	return found
}

// remembered is parse of path's content, run again only when the file
// changes. The value is shared: a caller copies it before changing it.
func remembered[T any](path string, parse func([]byte) T) (T, bool) {
	var none T
	info, err := os.Stat(path)
	if err != nil {
		return none, false
	}
	if v, ok := seen.files.Load(path); ok {
		if kept := v.(seenFile); kept.mtime.Equal(info.ModTime()) && kept.size == info.Size() {
			return kept.parsed.(T), true
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return none, false
	}
	parsed := parse(data)
	seen.files.Store(path, seenFile{info.ModTime(), info.Size(), parsed})
	return parsed, true
}
