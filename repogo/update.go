package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/hostupdate"
	"github.com/repogoapp/host/internal/release"
	"github.com/repogoapp/host/internal/service"
)

// restarter is how run learns where it was started from and asks to be
// started again, into the release an update put in its place.
type restarter struct {
	// root is what an update replaces: binary, or the app bundle holding it.
	root   string
	marker string
	// failed is why the last update was rolled back, for host.status.
	failed  string
	restart func()
}

// serve runs the host and, when an update asks, execs the new binary once
// run has shut everything down, so no agent, shell or action outlives it.
func serve(ctx context.Context, log *slog.Logger, port int, lan bool, relay *string) error {
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	marker, err := apphome.Path("update.json")
	if err != nil {
		return err
	}
	root := release.Root(binary)
	outcome, err := hostupdate.Resume(marker, root, release.Version)
	if err != nil {
		log.Error("update: settling the last update failed", "err", err)
	}
	if outcome.RolledBack {
		log.Error("update: new release kept failing to start; rolling back")
		return startAgain(ctx, binary)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var restart atomic.Bool
	err = run(runCtx, log, port, lan, relay, restarter{
		root: root, marker: marker, failed: outcome.Failed,
		restart: func() { restart.Store(true); cancel() },
	})
	if err != nil || !restart.Load() {
		return err
	}
	log.Info("update: restarting into the new release")
	return startAgain(ctx, binary)
}

// startAgain runs binary in this process's place. The service has its
// supervisor start binary fresh, since an exec in place can hang while other
// threads sit in blocking syscalls. Run by hand, exec is the only way on.
func startAgain(ctx context.Context, binary string) error {
	if !service.Supervised() {
		return hostupdate.Exec(binary)
	}
	// systemd's Restart=always starts binary once this process exits.
	if runtime.GOOS != "darwin" {
		return nil
	}
	// launchd leaves a job that exits stopped when its login domain is
	// on-demand only, as with no one at the console; kickstart -k kills this
	// process and starts binary either way.
	s, err := service.New()
	if err != nil {
		return err
	}
	// kickstart's SIGTERM cancels ctx: launchd is restarting the host.
	if err := s.Restart(ctx); err != nil && ctx.Err() == nil {
		return err
	}
	return nil
}

func update(ctx context.Context, now bool) error {
	var result hostupdate.Result
	if err := callWithin(ctx, 5*time.Minute, "host.update", map[string]bool{"now": now}, &result); err != nil {
		return err
	}
	switch {
	case result.To == "":
		fmt.Println("repogo is up to date (" + result.From + ").")
		return nil
	case result.Busy != nil:
		return fmt.Errorf("%s is available, but updating would stop %s; run update --now to stop them",
			result.To, busyText(*result.Busy))
	}
	fmt.Println("Updating repogo " + result.From + " to " + result.To + "…")
	// A host inside the desktop app waits on the app to download its release
	// (about 150 MB), install it and restart it; its own swap takes seconds.
	within := 30 * time.Second
	if release.InApp() != "" {
		fmt.Println("RepoGo is downloading the update; the host restarts once it's installed.")
		within = 5 * time.Minute
	}
	if err := waitReadyWithin(ctx, result.To, within); err != nil {
		return fmt.Errorf("%w; run repogo logs", err)
	}
	fmt.Println("Updated repogo to " + result.To + ".")
	return nil
}

func busyText(b hostupdate.Busy) string {
	var parts []string
	for _, c := range []struct {
		n    int
		noun string
	}{{b.Chats, "chat"}, {b.Terminals, "terminal"}, {b.Actions, "action"}} {
		switch {
		case c.n == 1:
			parts = append(parts, "1 "+c.noun)
		case c.n > 1:
			parts = append(parts, fmt.Sprintf("%d %ss", c.n, c.noun))
		}
	}
	return strings.Join(parts, ", ")
}
