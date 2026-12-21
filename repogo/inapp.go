package main

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"time"

	"github.com/repogoapp/host/internal/hostupdate"
	"github.com/repogoapp/host/internal/release"
)

// A host inside the desktop app updates with the app (release.AppFeed): it
// carries the app's version and reads the app's feed, an update is
// handed to the app as a repogo://update link, and the host restarts once the
// app has replaced the binary it runs from.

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

// appReplacedEvery is how often the host looks at its binary for the app's update.
const appReplacedEvery = 10 * time.Second

// watchAppReplaced restarts the host when the app's updater replaces the
// binary it runs from, whoever started that update, so the new host serves
// without waiting for a login or the app's next launch.
func watchAppReplaced(ctx context.Context, log *slog.Logger, restart func()) {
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
		log.Info("update: the app replaced this host; restarting into it")
		restart()
		return
	}
}
