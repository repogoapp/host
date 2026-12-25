// Package hints is what helps a user pick a project back up: the dev servers
// running from it and the actions it ran last.
package hints

import (
	"context"
	"errors"
	"sync"

	"github.com/repogoapp/host/internal/actions"
	"github.com/repogoapp/host/internal/files"
	"github.com/repogoapp/host/internal/ports"
)

// RecentActions is how many of the project's last actions Hints lists.
const RecentActions = 3

// Hints is one project's: each list empty when there is nothing to show.
type Hints struct {
	// Ports is the dev servers listening from inside the project.
	Ports []ports.Port `json:"ports" wire:"array"`
	// Actions is the project's last actions run, in actions.json's order.
	Actions []actions.Recent `json:"actions" wire:"array"`
}

type Deps struct {
	Paths   files.Container
	Actions *actions.Service
	// Ports reads the machine; ports.DevServers is the real one.
	Ports func(ctx context.Context, dir string) []ports.Port
}

type Service struct{ d Deps }

// New refuses Deps with a field unset.
func New(d Deps) (*Service, error) {
	if d.Paths == nil || d.Actions == nil || d.Ports == nil {
		return nil, errors.New("hints: missing a dependency")
	}
	return &Service{d}, nil
}

// Project is path's hints, the reads side by side.
func (s *Service) Project(ctx context.Context, path string) (Hints, error) {
	dir, err := s.d.Paths.Contain(path)
	if err != nil {
		return Hints{}, err
	}
	var h Hints
	var wg sync.WaitGroup
	wg.Go(func() { h.Ports = s.d.Ports(ctx, dir) })
	h.Actions, err = s.d.Actions.Recent(dir, RecentActions)
	wg.Wait()
	return h, err
}
