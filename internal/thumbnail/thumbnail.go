// Package thumbnail makes the small pictures a gallery draws images and videos
// by, and keeps each until its file changes or the folder is full.
package thumbnail

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/files"
	"github.com/repogoapp/host/internal/par"
)

const (
	// side is the longest side in pixels: a third of a phone's width at 3x.
	side    = 360
	quality = 70
	// atOnce bounds the full-size pictures held in memory together.
	atOnce = 2
	// maxWait bounds an answer when a file won't open; its thumbnail is still made.
	maxWait = 5 * time.Second
	// maxBytes is the most the folder holds; sweepEvery is how many are made
	// between looks at it.
	maxBytes   = 200 << 20
	sweepEvery = 500
	// touchAfter is how old a used thumbnail's date gets before it is renewed.
	touchAfter = 24 * time.Hour
)

// Maker makes thumbnails into one folder, each once however many ask.
type Maker struct {
	dir   string
	log   *slog.Logger
	slots chan struct{}

	mu     sync.Mutex
	making map[string]chan struct{}
	// failed is the files no thumbnail could be made of, until they change.
	failed map[string]bool
	made   int
}

// New keeps thumbnails in dir, made when first needed.
func New(dir string, log *slog.Logger) *Maker {
	return &Maker{dir: dir, log: log, slots: make(chan struct{}, atOnce), making: map[string]chan struct{}{}, failed: map[string]bool{}}
}

// Paths is each file's thumbnail, in order, made now when there is none: ""
// for a file that isn't an image or video, or that none could be made of.
func (m *Maker) Paths(ctx context.Context, in []files.Located) []string {
	ctx, cancel := context.WithTimeout(ctx, maxWait)
	defer cancel()
	return par.Map(in, 0, func(f files.Located) string {
		if !f.Found || !files.IsMedia(f.Path) {
			return ""
		}
		return m.path(ctx, f)
	})
}

func (m *Maker) path(ctx context.Context, f files.Located) string {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s\n%d\n%d", f.Path, f.Size, f.ModTime))
	key := hex.EncodeToString(sum[:16])
	if path := m.saved(key); path != "" {
		return path
	}
	m.mu.Lock()
	if m.failed[key] {
		m.mu.Unlock()
		return ""
	}
	done, ok := m.making[key]
	if !ok {
		done = make(chan struct{})
		m.making[key] = done
		// Not tied to ctx: another caller may be waiting for it too.
		go m.make(key, f.Path, done)
	}
	m.mu.Unlock()
	select {
	case <-done:
		return m.saved(key)
	case <-ctx.Done():
		return ""
	}
}

// saved is key's thumbnail when there is one, marked used.
func (m *Maker) saved(key string) string {
	for _, ext := range []string{".jpg", ".png"} {
		path := filepath.Join(m.dir, key+ext)
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if now := time.Now(); now.Sub(info.ModTime()) > touchAfter {
			_ = os.Chtimes(path, now, now)
		}
		return path
	}
	return ""
}

func (m *Maker) make(key, path string, done chan struct{}) {
	m.slots <- struct{}{}
	err := m.write(key, path)
	<-m.slots
	m.mu.Lock()
	delete(m.making, key)
	if err != nil {
		m.failed[key] = true
	}
	sweep := err == nil && m.made%sweepEvery == 0
	if err == nil {
		m.made++
	}
	m.mu.Unlock()
	close(done)
	if err != nil {
		m.log.Debug("thumbnail", "file", filepath.Base(path), "err", err)
	}
	if sweep {
		m.sweep(maxBytes)
	}
}

func (m *Maker) write(key, path string) error {
	img, err := draw(path)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	ext := ".jpg"
	if img.Opaque() {
		err = jpeg.Encode(&out, img, &jpeg.Options{Quality: quality})
	} else {
		ext = ".png" // see-through, which a JPEG would fill with black
		err = png.Encode(&out, img)
	}
	if err != nil {
		return err
	}
	return apphome.WriteFile(filepath.Join(m.dir, key+ext), out.Bytes(), 0o600)
}

func draw(path string) (*image.RGBA, error) {
	if !files.IsVideo(path) {
		return picture(path)
	}
	// A second in is past most fades; the start or middle stands in when that
	// frame is blank or past the end.
	var last *image.RGBA
	var err error
	for _, at := range []moment{{seconds: 1}, {part: 0.5}, {}} {
		img, frameErr := frame(path, at)
		if frameErr != nil {
			err = cmp.Or(err, frameErr)
			continue
		}
		if !blank(img) {
			return img, nil
		}
		last = cmp.Or(last, img)
	}
	if last == nil {
		return nil, err
	}
	return last, nil
}

// moment is a place in a video: so many seconds in, or a part of its length.
type moment struct {
	seconds, part float64
}

// blank is a picture of nearly one color, as a fade in or out is.
func blank(img *image.RGBA) bool {
	low, high := [3]uint8{255, 255, 255}, [3]uint8{}
	for i := 0; i+3 < len(img.Pix); i += 4 * 7 { // every 7th pixel is enough to tell
		for c := range 3 {
			low[c], high[c] = min(low[c], img.Pix[i+c]), max(high[c], img.Pix[i+c])
		}
	}
	for c := range 3 {
		if high[c] > low[c] && high[c]-low[c] > 24 {
			return false
		}
	}
	return true
}

// sweep removes the least recently used thumbnails until the rest fit in limit.
func (m *Maker) sweep(limit int64) {
	entries, err := os.ReadDir(m.dir)
	if err != nil {
		return
	}
	infos := make([]os.FileInfo, 0, len(entries))
	var total int64
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
			infos = append(infos, info)
			total += info.Size()
		}
	}
	slices.SortFunc(infos, func(a, b os.FileInfo) int { return a.ModTime().Compare(b.ModTime()) })
	for _, info := range infos {
		if total <= limit {
			return
		}
		if os.Remove(filepath.Join(m.dir, info.Name())) == nil {
			total -= info.Size()
		}
	}
}
