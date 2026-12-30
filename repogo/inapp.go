package main

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/hostupdate"
	"github.com/repogoapp/host/internal/release"
	"github.com/repogoapp/host/internal/service"
)

// A host inside the desktop app updates with the app (release.AppFeed): it
// carries the app's version and reads the app's feed, an update is
// handed to the app as a repogo://update link, and once the app has replaced
// the binary it runs from, the host restarts when idle (hostupdate.Replaced).

// updateDeps is the host's own updater, or for a host inside the app, one that
// asks the app.
func updateDeps(self restarter) hostupdate.Deps {
	d := hostupdate.Deps{
		Version: release.Version, Root: self.root, Marker: self.marker,
		Latest: release.Latest, Stage: release.Stage, Restart: self.restart,
	}
	if release.IsDev() {
		return devUpdate(d, release.BundledVersion, os.Getenv(devRestartEnv), devRestartDelay)
	}
	app := release.InApp()
	if app == "" {
		return d
	}
	d.Latest = release.LatestApp
	d.Handoff = func(ctx context.Context) error {
		// -g leaves the app where it is: the update is the phone's errand, not the Mac's.
		return exec.CommandContext(ctx, "open", "-g", "-a", app, "repogo://update").Run()
	}
	return d
}

// appReplacedEvery is how often the host looks at its binary for the app's
// update: one stat, so often enough that an idle host restarts at once.
const appReplacedEvery = time.Second

// appDeletedAfter is how long the binary has to be gone to mean RepoGo was
// deleted: an update leaves it missing only while the new one is moved in.
// A var for tests.
var appDeletedAfter = 20 * time.Second

// appLooked hears that the binary was read at the start, and each look that
// finds it missing. A var for tests.
var appLooked = func(found bool) {}

// watchApp calls replaced with the new version once the app's updater
// replaces exe, the binary the host runs from, whoever started that update, and
// deleted once RepoGo is trashed: it would otherwise go on serving phones
// from memory.
func watchApp(ctx context.Context, log *slog.Logger, exe string, replaced func(ctx context.Context, to string), deleted func()) {
	started, err := os.Stat(exe)
	if err != nil {
		return
	}
	appLooked(true)
	ticker := time.NewTicker(appReplacedEvery)
	defer ticker.Stop()
	seen := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		now, err := os.Stat(exe)
		if errors.Is(err, fs.ErrNotExist) {
			appLooked(false)
			if time.Since(seen) < appDeletedAfter {
				continue
			}
			log.Info("RepoGo was deleted; stopping its host")
			deleted()
			return
		}
		seen = time.Now()
		if err != nil || os.SameFile(started, now) && now.ModTime().Equal(started.ModTime()) {
			continue
		}
		// Asked of the new binary itself, which also shows that it runs.
		out, err := exec.CommandContext(ctx, exe, "version").Output()
		if err != nil {
			log.Warn("update: the app replaced this host, but the new one doesn't run yet", "err", err)
			ticker.Reset(10 * appReplacedEvery)
			continue
		}
		to := strings.TrimSpace(string(out))
		log.Info("update: the app replaced this host; restarting into it once idle", "to", to)
		replaced(ctx, to)
		return
	}
}

// stopDeleted unloads the login item's job, which stops this host and keeps
// launchd from starting it again. RepoGo registers it again if it's reinstalled.
// A host the app runs as its child has no job, so it only exits.
func stopDeleted(ctx context.Context, log *slog.Logger) {
	if service.Supervised() {
		svc, err := service.New()
		if err == nil {
			err = svc.Stop(ctx)
		}
		if err != nil && ctx.Err() == nil {
			log.Warn("the login item didn't unload", "err", err)
		}
	}
	if self, err := os.FindProcess(os.Getpid()); err == nil {
		_ = self.Signal(os.Interrupt)
	}
}
