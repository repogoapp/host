// Package chatswitch decides whether a message may change providers.
package chatswitch

import (
	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/errkind"
)

// Head distinguishes two visits to the same provider.
type Head struct {
	Agent    agent.Kind
	Position int
}

type State struct {
	Head
	Status     agent.ChatStatus
	Queued     bool
	Background bool
}

var (
	ErrStale    = errkind.New(errkind.Unavailable, "the chat has changed since, check it and send again")
	ErrBusy     = errkind.New(errkind.Unavailable, "finish the chat's pending work before switching agents")
	ErrImplicit = errkind.New(errkind.Invalid, "switching agents requires an explicit request")
)

// Decide returns true only for a switch. Changing models on the same
// provider stays on the normal send path, including its queue and steer.
func Decide(now State, expected Head, target agent.Kind, explicit bool) (bool, error) {
	if now.Agent == "" || now.Position < 0 || target == "" {
		return false, errkind.ErrInvalid
	}
	if expected != now.Head {
		return false, ErrStale
	}
	if target == now.Agent {
		return false, nil
	}
	if !explicit {
		return false, ErrImplicit
	}
	if now.Status.Active() || now.Queued || now.Background {
		return false, ErrBusy
	}
	return true, nil
}
