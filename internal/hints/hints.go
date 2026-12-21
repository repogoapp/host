// Package hints is what helps a user pick a project back up: the simulators
// holding its apps, the dev servers running from it and the actions it ran
// last.
package hints

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"github.com/repogoapp/host/internal/actions"
	"github.com/repogoapp/host/internal/files"
	"github.com/repogoapp/host/internal/ports"
	"github.com/repogoapp/host/internal/project"
	"github.com/repogoapp/host/internal/screens"
)

// RecentActions is how many of the project's last actions Hints lists.
const RecentActions = 3

// Hints is one project's: each list empty when there is nothing to show, or
// when this host can't tell (no simulators off a Mac).
type Hints struct {
	// Sims is the simulators holding one of the project's apps, newest install first.
	Sims []screens.Install `json:"sims" wire:"array"`
	// Ports is the dev servers listening from inside the project.
	Ports []ports.Port `json:"ports" wire:"array"`
	// Actions is the project's last actions run, newest first.
	Actions []actions.Recent `json:"actions" wire:"array"`
}

type Deps struct {
	Paths   files.Container
	Actions *actions.Service
	Log     *slog.Logger

	// Sims, Ports and BundleIDs read the machine; System is the real ones.
	Sims      func(ctx context.Context, bundleIDs []string) ([]screens.Install, error)
	Ports     func(ctx context.Context, dir string) []ports.Port
	BundleIDs func(dir string) []string
}

type Service struct{ d Deps }

// New refuses Deps with a field unset.
func New(d Deps) (*Service, error) {
	if d.Paths == nil || d.Actions == nil || d.Log == nil || d.Sims == nil || d.Ports == nil || d.BundleIDs == nil {
		return nil, errors.New("hints: missing a dependency")
	}
	return &Service{d: d}, nil
}

// Project is path's hints. The three reads run side by side; a simulator
// read that fails costs only the sims.
func (s *Service) Project(ctx context.Context, path string) (Hints, error) {
	dir, err := s.d.Paths.Contain(path)
	if err != nil {
		return Hints{}, err
	}
	h := Hints{Sims: []screens.Install{}}
	var wg sync.WaitGroup
	wg.Go(func() {
		sims, err := s.d.Sims(ctx, s.d.BundleIDs(dir))
		if err != nil {
			s.d.Log.Warn("hints: simulators not read", "err", err)
			return
		}
		h.Sims = sims
	})
	wg.Go(func() { h.Ports = s.d.Ports(ctx, dir) })
	h.Actions, err = s.d.Actions.Recent(dir, RecentActions)
	wg.Wait()
	return h, err
}

// System is the real machine reads.
func System(d Deps) Deps {
	d.Sims, d.Ports, d.BundleIDs = screens.Installs, ports.ListPorts, project.BundleIDs
	return d
}
