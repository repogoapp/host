// Package voice is the `voice.*` methods: RepoGo Mic, the driver that lets a
// phone's mic be this Mac's default input; internal/micdriver does the work.
package voice

import (
	"context"
	"runtime"
	"sync"

	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/micdriver"
	"github.com/repogoapp/host/internal/rpc"
)

// StateUnsupported is a host that isn't on a Mac, which has no RepoGo Mic.
const StateUnsupported = "unsupported"

type StatusResult struct {
	// State is unsupported, unbundled (this host ships no driver),
	// not_installed, restart (installed, Core Audio hasn't loaded it), update
	// (this host ships a newer build) or ready.
	State string `json:"state"`
}

var installing sync.Mutex

func Register(r *rpc.Router) {
	rpc.Add(r, "voice.status", status)
	// Local: the password dialog shows on the Mac, for someone at it.
	// Detached: a driver copied in with Core Audio not yet restarted is
	// worse than an install that finishes unobserved.
	rpc.Add(r, "voice.install", install, rpc.Local, rpc.Detached)
}

func status(context.Context, rpc.Caller, rpc.None) (StatusResult, error) {
	if runtime.GOOS != "darwin" {
		return StatusResult{State: StateUnsupported}, nil
	}
	return StatusResult{State: micdriver.Read().State()}, nil
}

// install installs or updates RepoGo Mic after macOS's password dialog.
func install(ctx context.Context, c rpc.Caller, _ rpc.None) (StatusResult, error) {
	if runtime.GOOS != "darwin" {
		return StatusResult{}, errkind.New(errkind.Unavailable, "RepoGo Mic needs a Mac")
	}
	if !installing.TryLock() {
		return StatusResult{}, errkind.New(errkind.Unavailable, "RepoGo Mic is already being installed")
	}
	defer installing.Unlock()
	if err := micdriver.Install(ctx, micdriver.Dialog); err != nil {
		return StatusResult{}, err
	}
	return status(ctx, c, rpc.None{})
}
