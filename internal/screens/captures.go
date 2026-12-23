package screens

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/errkind"
)

// The screenshots and recordings kept under the host's tmp/screens, for the
// app's gallery. The files are the record: nothing else stores them.

// Capture is one kept screenshot or recording.
type Capture struct {
	// Screen is the simulator or emulator it's of, by its id in screens.list.
	Screen string `json:"screen"`
	// Name is what that screen is called; empty once it's gone.
	Name    string      `json:"name"`
	Kind    CaptureKind `json:"kind"`
	Path    string      `json:"path"`
	Size    int64       `json:"size"`
	TakenAt int64       `json:"taken_at"` // Unix milliseconds
}

type CaptureKind string

const (
	CaptureScreenshot CaptureKind = "screenshot"
	CaptureRecording  CaptureKind = "recording"
)

func (CaptureKind) Values() []string { return []string{"screenshot", "recording"} }

// CaptureFilter is the kinds a list is asked for; empty is all.
type CaptureFilter string

const CaptureFilterAll CaptureFilter = "all"

func (CaptureFilter) Values() []string { return []string{"all", "screenshot", "recording"} }

// captureFile reads what newScreenFile named: the screen, when, and the kind.
var captureFile = regexp.MustCompile(`^(.+)-(\d{13})(?:-\d)?(\.png|\.jpg|\.mp4|\.webm)$`)

// Captures lists the kept screenshots and recordings, newest first: one
// screen's when id is given, and one kind's unless filter is all.
func (m *Manager) Captures(ctx context.Context, id string, filter CaptureFilter) ([]Capture, error) {
	if filter != "" && !slices.Contains(filter.Values(), string(filter)) {
		return nil, errInvalid.Errorf("kind is all, screenshot or recording")
	}
	dir, err := apphome.Path("tmp", "screens")
	if err != nil {
		return nil, err
	}
	captures, err := capturesIn(dir, id, filter, m.recordingPaths())
	if err != nil || len(captures) == 0 {
		return captures, err
	}
	// A platform whose tools fail only leaves its captures unnamed.
	screens, _ := List(ctx)
	for i := range captures {
		for _, s := range screens {
			if fileID(s.ID) == captures[i].Screen {
				captures[i].Screen, captures[i].Name = s.ID, s.Name
				break
			}
		}
	}
	return captures, nil
}

// capturesIn reads dir's captures, less those still being recorded.
func capturesIn(dir, id string, filter CaptureFilter, recording []string) ([]Capture, error) {
	captures := []Capture{}
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return captures, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		parts := captureFile.FindStringSubmatch(e.Name())
		if parts == nil || (id != "" && parts[1] != fileID(id)) {
			continue
		}
		kind := CaptureScreenshot
		if parts[3] == ".mp4" || parts[3] == ".webm" {
			kind = CaptureRecording
		}
		if filter != "" && filter != CaptureFilterAll && string(filter) != string(kind) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 || slices.Contains(recording, path) {
			continue
		}
		at, _ := strconv.ParseInt(parts[2], 10, 64)
		captures = append(captures, Capture{Screen: parts[1], Kind: kind, Path: path, Size: info.Size(), TakenAt: at})
	}
	slices.SortFunc(captures, func(a, b Capture) int {
		return cmp.Or(cmp.Compare(b.TakenAt, a.TakenAt), strings.Compare(b.Path, a.Path))
	})
	return captures, nil
}

// DeleteCapture removes one kept screenshot or recording, by the path
// Captures gave it, and nothing outside its folder. One already gone is fine.
func (m *Manager) DeleteCapture(path string) error {
	dir, err := apphome.Path("tmp", "screens")
	if err != nil {
		return err
	}
	if filepath.Dir(path) != dir || !captureFile.MatchString(filepath.Base(path)) {
		return errkind.ErrNotFound
	}
	if slices.Contains(m.recordingPaths(), path) {
		return errInvalid.Errorf("it's still being recorded: stop it first")
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// keepScreenshot saves a screenshot the app took beside the recordings, for
// the gallery. The app has its picture either way, so a failure is only logged.
func (m *Manager) keepScreenshot(id string, shot []byte) {
	path, err := newScreenFile(id, ".jpg")
	if err == nil {
		err = os.WriteFile(path, shot, 0o600)
	}
	if err != nil {
		m.log.Warn("couldn't keep a screenshot", "screen", id, "err", err)
	}
}
