package main

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/hostupdate"
	"github.com/repogoapp/host/internal/release"
)

// devRestartEnv is restart.sh's own path, which it hands the host it starts.
const devRestartEnv = "REPOGO_RESTART_SCRIPT"

// devRestartDelay lets the reply reach the phone before the script stops this host.
const devRestartDelay = time.Second

// devUpdate makes d update a development host, so a phone's "needs an update"
// can be tried on it: script (restart.sh) builds, version (dev-version.txt)
// goes one up, and script restarts into it. A version that is no release
// number leaves d refusing, as without one.
func devUpdate(d hostupdate.Deps, version, script string, delay time.Duration) hostupdate.Deps {
	next := nextDevVersion(version)
	if next == "" || script == "" {
		return d
	}
	d.Version = version
	d.Latest = func(context.Context) (release.Manifest, error) { return release.Manifest{Version: next}, nil }
	d.Handoff = func(ctx context.Context) error {
		// Built first, so code that doesn't compile is the phone's answer and
		// this host keeps running with its number.
		if out, err := exec.CommandContext(ctx, script, "-build").CombinedOutput(); err != nil {
			return errkind.New(errkind.Unavailable, "the host didn't build: "+strings.TrimSpace(string(out)))
		}
		file := filepath.Join(filepath.Dir(script), "..", "dev-version.txt")
		if err := os.WriteFile(file, []byte(next+"\n"), 0o644); err != nil {
			return err
		}
		time.AfterFunc(delay, func() {
			if err := exec.Command(script).Run(); err != nil {
				slog.Error("update: the restart script failed", "err", err)
			}
		})
		return nil
	}
	return d
}

// nextDevVersion is version with its last number one up, or "" for anything
// but three numbers.
func nextDevVersion(version string) string {
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return ""
	}
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 31)
		if err != nil {
			return ""
		}
		if i == 2 {
			parts[i] = strconv.FormatUint(n+1, 10)
		}
	}
	return strings.Join(parts, ".")
}
