// Package hints is what helps a user pick a project back up: its apps, the
// simulators holding them, the dev servers running from it and the actions it
// ran last.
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
	// Sims is the iOS simulators and Android emulators holding one of the
	// project's apps, newest install first. An emulator that's off is as last seen.
	Sims []screens.Install `json:"sims" wire:"array"`
	// Ports is the dev servers listening from inside the project.
	Ports []ports.Port `json:"ports" wire:"array"`
	// Actions is the project's last actions run, in actions.json's order.
	Actions []actions.Recent `json:"actions" wire:"array"`
	// Apps is the apps the project holds, by folder; a sim's bundle_id is one of an app's ids.
	Apps []App `json:"apps,omitempty"`
	// Phones is the real iPhones, iPads and Android phones paired with or connected to this host, the
	// project's apps on them or not, as last checked: those ready first.
	Phones []Phone `json:"phones,omitempty"`
	// AppRuns is which of the sims' and phones' apps projects.run_app can build and open
	// again, and its runs on a screen or phone the app isn't on yet, going or just failed.
	AppRuns []AppRun `json:"app_runs,omitempty"`
	// Checking is true while the phones are being asked: read again in a second or two for their news.
	Checking bool `json:"checking,omitempty"`
}

type Deps struct {
	Paths   files.Container
	Actions *actions.Service
	Store   Store
	Log     *slog.Logger

	// Sims, Ports, Apps and Phones read the machine; System is the real ones.
	Sims  func(ctx context.Context, bundleIDs []string) ([]screens.Install, error)
	Ports func(ctx context.Context, dir string) []ports.Port
	Apps  func(dir string) []project.App
	// Builds is how the project's apps are built.
	Builds func(dir string) project.Builds
	// Simulator is an iOS simulator by its id.
	Simulator func(ctx context.Context, id string) (screens.Screen, bool)
	// Boot starts a simulator or emulator, and waits for it.
	Boot func(ctx context.Context, screenID string) error
	// Phones takes seconds, so it runs beside a call, never in it.
	Phones func(ctx context.Context, ids []string) []screens.Handset
}

type Service struct {
	d Deps

	mu     sync.Mutex
	checks map[string]*phoneCheck // by project folder
	phones []screens.Handset      // as last checked
}

// New refuses Deps with a field unset.
func New(d Deps) (*Service, error) {
	if d.Paths == nil || d.Actions == nil || d.Store == nil || d.Log == nil || d.Sims == nil || d.Ports == nil || d.Apps == nil || d.Builds == nil || d.Boot == nil || d.Simulator == nil || d.Phones == nil {
		return nil, errors.New("hints: missing a dependency")
	}
	return &Service{d: d, checks: map[string]*phoneCheck{}}, nil
}

// Project is path's hints. The reads run side by side, the simulators' after
// the apps they look for; one that fails costs only the sims.
func (s *Service) Project(ctx context.Context, path string) (Hints, error) {
	dir, err := s.d.Paths.Contain(path)
	if err != nil {
		return Hints{}, err
	}
	h := Hints{Sims: []screens.Install{}}
	var wg sync.WaitGroup
	wg.Go(func() {
		apps := s.d.Apps(dir)
		h.Checking = s.checkPhones(dir, apps, false)
		var err error
		if h.Apps, err = s.withPhones(apps); err != nil {
			s.d.Log.Warn("hints: phones not read", "err", err)
		}
		h.Sims = s.installs(ctx, apps)
		builds := s.d.Builds(dir)
		for i := range h.Apps {
			h.Apps[i].RunOn = runOn(builds, h.Apps[i].App)
		}
		h.Phones = s.phonesNow()
		if h.AppRuns, err = s.appRuns(ctx, dir, builds, h.Apps, h.Sims); err != nil {
			s.d.Log.Warn("hints: app runs not read", "err", err)
		}
	})
	wg.Go(func() { h.Ports = s.d.Ports(ctx, dir) })
	h.Actions, err = s.d.Actions.Recent(dir, RecentActions)
	wg.Wait()
	return h, err
}

// System is the real machine reads.
func System(d Deps) Deps {
	d.Sims, d.Ports, d.Apps, d.Phones = screens.Installs, ports.ListPorts, project.Apps, screens.Phones
	d.Builds, d.Boot, d.Simulator = project.BuildsOf, screens.Boot, screens.Simulator
	return d
}
