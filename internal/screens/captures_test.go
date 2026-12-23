package screens

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeCapture(t *testing.T, dir, name string, size int, age time.Duration) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-age)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestCapturesInFiltersAndSorts(t *testing.T) {
	dir := t.TempDir()
	writeCapture(t, dir, "PHONE-1-1797928758095.png", 3, 0)
	writeCapture(t, dir, "PHONE-1-1797928758099-1.jpg", 3, 0)
	writeCapture(t, dir, "Pixel_11-1797928758100.webm", 3, 0)
	writeCapture(t, dir, "PHONE-1-1797928758101.mp4", 0, 0) // empty
	running := writeCapture(t, dir, "PHONE-1-1797928758102.mp4", 3, 0)
	writeCapture(t, dir, "notes.txt", 3, 0)

	for _, c := range []struct {
		id     string
		filter CaptureFilter
		want   []int64
	}{
		{"", "", []int64{1797928758100, 1797928758099, 1797928758095}},
		{"", CaptureFilterAll, []int64{1797928758100, 1797928758099, 1797928758095}},
		{"PHONE-1", "", []int64{1797928758099, 1797928758095}},
		{"PHONE", "", nil},
		{"Pixel 11", "", nil},
		{"", "recording", []int64{1797928758100}},
		{"PHONE-1", "recording", nil},
	} {
		got, err := capturesIn(dir, c.id, c.filter, []string{running})
		if err != nil {
			t.Fatal(err)
		}
		if got == nil || len(got) != len(c.want) {
			t.Fatalf("%q %q: %+v", c.id, c.filter, got)
		}
		for i, at := range c.want {
			if got[i].TakenAt != at {
				t.Fatalf("%q %q: %+v", c.id, c.filter, got)
			}
		}
	}
	if got, err := capturesIn(filepath.Join(dir, "missing"), "", "", nil); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("no folder yet: %v %v", got, err)
	}
}

func TestDeleteCaptureStaysInItsFolder(t *testing.T) {
	home := t.TempDir()
	t.Setenv("REPOGO_HOME", home)
	dir := filepath.Join(home, "tmp", "screens")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	m := &Manager{log: slog.New(slog.DiscardHandler)}
	outside := writeCapture(t, home, "PHONE-1797928758095.png", 3, 0)
	other := writeCapture(t, dir, "notes.txt", 3, 0)
	for _, path := range []string{outside, other, filepath.Join(dir, "..", "..", filepath.Base(outside)), dir + "/../../" + filepath.Base(outside), ""} {
		if err := m.DeleteCapture(path); err == nil {
			t.Fatalf("%q was deleted", path)
		}
	}
	mine := writeCapture(t, dir, "PHONE-1797928758095.png", 3, 0)
	for range 2 { // the second finds it already gone
		if err := m.DeleteCapture(mine); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(mine); !os.IsNotExist(err) {
		t.Fatalf("still there: %v", err)
	}
}

func TestSweepScreenFilesByAgeThenSize(t *testing.T) {
	dir := t.TempDir()
	old := writeCapture(t, dir, "a-1797928758095.png", 1, 48*time.Hour)
	first := writeCapture(t, dir, "a-1797928758096.png", 10, 3*time.Hour)
	second := writeCapture(t, dir, "a-1797928758097.png", 10, 2*time.Hour)
	third := writeCapture(t, dir, "a-1797928758098.png", 10, time.Hour)
	sweepScreenFiles(dir, time.Now().Add(-24*time.Hour), 20)
	for path, kept := range map[string]bool{old: false, first: false, second: true, third: true} {
		if _, err := os.Stat(path); (err == nil) != kept {
			t.Fatalf("%s kept: %v", filepath.Base(path), err == nil)
		}
	}
}
