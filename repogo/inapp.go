package main

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/hostupdate"
	"github.com/repogoapp/host/internal/release"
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

// watchAppReplaced calls replaced with the new version once the app's updater
// replaces the binary the host runs from, whoever started that update.
func watchAppReplaced(ctx context.Context, log *slog.Logger, replaced func(ctx context.Context, to string)) {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	started, err := os.Stat(exe)
	if err != nil {
		return
	}
	ticker := time.NewTicker(appReplacedEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		now, err := os.Stat(exe)
		// Missing mid-update: look again once the app has moved the new one in.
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
