//go:build darwin && cgo

package capture

import (
	"os"
	"testing"

	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/filelock"
)

func TestAudioLockSurvivesHostHomeChanges(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	first, err := lockAudio()
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	t.Setenv(apphome.EnvVar, t.TempDir())
	other, err := os.OpenFile(first.Name(), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if held, err := filelock.TryLock(other); !held {
		t.Fatalf("second helper wasn't excluded: %v", err)
	}
	first.Close()
	second, err := lockAudio()
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if held, err := filelock.TryLock(other); !held {
		t.Fatalf("different host homes didn't lock the same file: %v", err)
	}
	second.Close()
	if _, err := filelock.TryLock(other); err != nil {
		t.Fatalf("lock survived helper exit: %v", err)
	}
}
