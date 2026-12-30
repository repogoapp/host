package main

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/hostupdate"
	"github.com/repogoapp/host/internal/testwait"
)

type idleTurns struct{}

func (idleTurns) GuardUpdate(bool, bool) error  { return nil }
func (idleTurns) ActiveChats() int              { return 0 }
func (idleTurns) StopAll(context.Context) error { return nil }

// devHost is a checkout whose restart script runs build for -build, and
// otherwise leaves a file saying it restarted.
func devHost(t *testing.T, build string) (dir string, u *hostupdate.Updater) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("restart.sh is a shell script")
	}
	dir = t.TempDir()
	script := filepath.Join(dir, "scripts", "restart.sh")
	if err := os.MkdirAll(filepath.Dir(script), 0o755); err != nil {
		t.Fatal(err)
	}
	body := "#!/bin/sh\nif [ \"$1\" = -build ]; then " + build + "; fi\ntouch '" + filepath.Join(dir, "restarted") + "'\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "dev-version.txt"), []byte("0.1.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	none := func() int { return 0 }
	d := hostupdate.Deps{Version: "dev", Turns: idleTurns{}, Terminals: none, Actions: none}
	return dir, hostupdate.New(devUpdate(d, "0.1.0", script, 0))
}

func savedDevVersion(t *testing.T, dir string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "dev-version.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func TestADevelopmentHostRaisesItsNumberAndRestarts(t *testing.T) {
	dir, u := devHost(t, "exit 0")
	got, err := u.Update(t.Context(), false)
	if err != nil || got.From != "0.1.0" || got.To != "0.1.1" {
		t.Fatalf("result %+v, err %v; want 0.1.0 to 0.1.1", got, err)
	}
	if v := savedDevVersion(t, dir); v != "0.1.1" {
		t.Fatalf("dev-version.txt says %q, want 0.1.1", v)
	}
	testwait.For(t, "the restart script to run", func() bool {
		_, err := os.Stat(filepath.Join(dir, "restarted"))
		return err == nil
	})
}

func TestADevelopmentHostThatDoesNotBuildKeepsItsNumber(t *testing.T) {
	dir, u := devHost(t, "echo 'undefined: x'; exit 1")
	_, err := u.Update(t.Context(), false)
	if err == nil || !strings.Contains(err.Error(), "undefined: x") {
		t.Fatalf("err %v, want what the build said", err)
	}
	if v := savedDevVersion(t, dir); v != "0.1.0" {
		t.Fatalf("dev-version.txt says %q, want 0.1.0", v)
	}
}

func TestNextDevVersion(t *testing.T) {
	for version, want := range map[string]string{"0.1.0": "0.1.1", "0.1.9": "0.1.10", "": "", "dev": "", "0.1": "", "0.1.x": ""} {
		if got := nextDevVersion(version); got != want {
			t.Errorf("nextDevVersion(%q) = %q, want %q", version, got, want)
		}
	}
}
