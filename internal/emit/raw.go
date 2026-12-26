package emit

import (
	"encoding/json"
	"errors"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/errkind"
)

var (
	// ErrUnknown is an event name no producer declared.
	ErrUnknown = errkind.New(errkind.Invalid, "no such event")
	// ErrOffline is a device with no socket open to this host.
	ErrOffline = errkind.New(errkind.Unavailable, "the device isn't connected")
)

// raw is an event whose payload is already JSON, as a developer wrote it.
type raw struct {
	method string
	params json.RawMessage
}

func (r raw) Method() string               { return r.method }
func (r raw) MarshalJSON() ([]byte, error) { return r.params, nil }

// Raw sends a declared event with params exactly as given, to one device or,
// when to is empty, to every device All reaches. For trying what a client
// does with an event: nothing checks that params fit it, and no room's state
// changes.
func (e *Emitter) Raw(to device.ID, method string, params json.RawMessage) error {
	if !declared(method) {
		return ErrUnknown.Errorf("%s", method)
	}
	if len(params) == 0 {
		params = json.RawMessage("{}")
	}
	if !json.Valid(params) {
		return errkind.ErrInvalid.Errorf("params aren't JSON")
	}
	ev := raw{method: method, params: params}
	if to == "" {
		e.All(ev)
		return nil
	}
	if err := e.To(to, ev); errors.Is(err, ErrNoRoute) {
		return ErrOffline
	} else if err != nil {
		return err
	}
	return nil
}

func declared(method string) bool {
	catalogMu.Lock()
	defer catalogMu.Unlock()
	_, ok := catalog[method]
	return ok
}
