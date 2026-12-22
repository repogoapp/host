package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/hostinfo"
	"github.com/repogoapp/host/internal/remotehost"
	"github.com/repogoapp/host/internal/service"
)

func TestDesktopOwnerSurvivesStopUntilDeleted(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(dir, "RepoGo.app")
	bin := filepath.Join(app, "Contents/Resources/bin/repogo")
	if err := apphome.WriteFile(bin, nil, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, remotehost.HostBinFile), []byte(bin+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got, err := desktopOwner(dir); err != nil || got != app {
		t.Fatalf("%q, %v", got, err)
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	if got, err := desktopOwner(dir); err != nil || got != "" {
		t.Fatalf("%q, %v", got, err)
	}
}

func TestSwitchRequiresExpectedAnswer(t *testing.T) {
	status := hostinfo.Status{HostID: "one", Install: "app", HostVersion: "0.1.59", Version: "1.0.0"}
	if !matchesInstallation(status, "one", "app", "0.1.59") {
		t.Fatal("expected app refused")
	}
	for _, wrong := range []hostinfo.Status{
		{HostID: "two", Install: "app", HostVersion: "0.1.59"},
		{HostID: "one", Install: "cli", HostVersion: "0.1.59"},
		{HostID: "one", Install: "app", Version: "0.1.59"},
		{HostID: "one", Install: "app", HostVersion: "0.1.58"},
	} {
		if matchesInstallation(wrong, "one", "app", "0.1.59") {
			t.Fatal("accepted wrong installation")
		}
	}
}

func TestStoppedDesktopPreventsInstallation(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("login items are macOS only")
	}
	dir := t.TempDir()
	t.Setenv(apphome.EnvVar, dir)
	bin := filepath.Join(dir, "RepoGo.app", "Contents/Resources/bin/repogo")
	if err := apphome.WriteFile(bin, nil, 0700); err != nil {
		t.Fatal(err)
	}
	if err := apphome.WriteFile(filepath.Join(dir, remotehost.HostBinFile), []byte(bin), 0600); err != nil {
		t.Fatal(err)
	}
	changed := false
	change := func() error { changed = true; return nil }
	if err := changeService(t.Context(), false, change); !errors.Is(err, service.ErrDesktopApp) || changed {
		t.Fatalf("stopped app: %v", err)
	}
	answering(t, true, "n\n")
	if err := changeService(t.Context(), true, change); !errors.Is(err, errDeclined) || changed {
		t.Fatalf("decline: %v", err)
	}
	if err := os.Remove(bin); err != nil {
		t.Fatal(err)
	}
	if err := changeService(t.Context(), false, change); err != nil || !changed {
		t.Fatalf("deleted app: %v", err)
	}
}
