package thumbnail

import (
	"bytes"
	"image"
	"image/color"
	_ "image/jpeg"
	"image/png"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/files"
)

func maker(t *testing.T) *Maker {
	return New(filepath.Join(t.TempDir(), "thumbnails"), slog.New(slog.DiscardHandler))
}

// located writes a width by height PNG, its left half red and its right half
// right, and answers it as files finds it.
func located(t *testing.T, name string, width, height int, right color.Color) files.Located {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			if x < width/2 {
				img.Set(x, y, color.NRGBA{R: 255, A: 255})
			} else {
				img.Set(x, y, right)
			}
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return files.Located{Found: true, Path: path, Size: int64(b.Len()), ModTime: 1}
}

func decoded(t *testing.T, path string) image.Image {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	img, _, err := image.Decode(f)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func TestPathsDrawsEachImageSmall(t *testing.T) {
	m := maker(t)
	blue, clear := color.NRGBA{B: 255, A: 255}, color.NRGBA{}
	got := m.Paths(t.Context(), []files.Located{
		located(t, "wide.png", 1440, 720, blue),
		located(t, "clear.png", 720, 720, clear),
		{Found: true, Path: "/notes.pdf"},
		{Path: "/gone.png"},
	})
	if !strings.HasSuffix(got[0], ".jpg") || !strings.HasSuffix(got[1], ".png") || got[2] != "" || got[3] != "" {
		t.Fatalf("Paths = %q", got)
	}
	wide := decoded(t, got[0])
	if size := wide.Bounds().Size(); size != image.Pt(360, 180) {
		t.Errorf("wide is %v", size)
	}
	r, _, b, _ := wide.At(20, 90).RGBA()
	if r < 0xe000 || b > 0x2000 {
		t.Errorf("the left is red %x, blue %x", r, b)
	}
	if _, _, _, a := decoded(t, got[1]).At(300, 90).RGBA(); a != 0 {
		t.Errorf("the see-through half has alpha %x", a)
	}
}

func TestPathsKeepsOneUntilTheFileChanges(t *testing.T) {
	m := maker(t)
	f := located(t, "a.png", 400, 400, color.White)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { m.Paths(t.Context(), []files.Located{f, f}) })
	}
	wg.Wait()
	if m.made != 1 {
		t.Errorf("made %d for one file", m.made)
	}
	first := m.Paths(t.Context(), []files.Located{f})[0]
	f.ModTime++
	if next := m.Paths(t.Context(), []files.Located{f})[0]; next == "" || next == first {
		t.Errorf("a changed file's is %q, was %q", next, first)
	}
}

func TestPathsTriesABrokenFileOnce(t *testing.T) {
	m := maker(t)
	broken := located(t, "a.png", 40, 40, color.White)
	whole, err := os.ReadFile(broken.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(broken.Path, []byte("not a picture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := m.Paths(t.Context(), []files.Located{broken})[0]; got != "" {
		t.Fatalf("a broken file has %q", got)
	}
	if err := os.WriteFile(broken.Path, whole, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := m.Paths(t.Context(), []files.Located{broken})[0]; got != "" {
		t.Errorf("it was tried again: %q", got)
	}
	broken.ModTime++
	if got := m.Paths(t.Context(), []files.Located{broken})[0]; got == "" {
		t.Error("a mended file has none")
	}
}

func TestSweepKeepsTheLastUsed(t *testing.T) {
	m := maker(t)
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for i, name := range []string{"new.jpg", "old.jpg", "older.jpg"} {
		path := filepath.Join(m.dir, name)
		if err := os.WriteFile(path, make([]byte, 100), 0o600); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(-time.Duration(i) * 48 * time.Hour)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	m.saved("older") // used again, so old goes first
	m.sweep(200)
	if m.saved("new") == "" || m.saved("older") == "" || m.saved("old") != "" {
		t.Error("the least recently used is kept")
	}
}

func TestBlank(t *testing.T) {
	flat := image.NewRGBA(image.Rect(0, 0, 60, 60))
	if !blank(flat) {
		t.Error("black isn't blank")
	}
	for i := range 60 {
		flat.Set(i, i, color.White)
		flat.Set(i, 0, color.White)
	}
	if blank(flat) {
		t.Error("a drawn frame is blank")
	}
}
