package capture

import (
	"errors"
	"os"
	"sync"

	"github.com/repogoapp/host/internal/apphome"
)

// RepoGo Mic's devices (packaging/macos/RepoGoMic): the input apps hear,
// and the hidden output a mic child plays the phone into.
const (
	RepoGoMicUID     = "app.repogo.mic"
	RepoGoMicFeedUID = "app.repogo.mic.feed"
	// RepoGoMicName is the input's name, as the phone shows it.
	RepoGoMicName = "RepoGo Mic"
)

// AudioInput is one audio input that can be the default.
type AudioInput struct {
	UID string
	// Virtual is a device with no hardware behind it, an aggregate or a
	// driver like RepoGo Mic: never one to fall back to.
	Virtual bool
}

// Inputs is the Mac's audio inputs.
type Inputs interface {
	// Default is the default input's UID, "" for none.
	Default() string
	SetDefault(uid string) error
	// List is every input that can be the default.
	List() []AudioInput
}

var errNoInput = errors.New("no other input to switch to")

// saved is the input RepoGo Mic replaced as the default, kept on disk so a
// host that dies with a mic on puts it back when it starts again.
type saved struct {
	Previous string `json:"previous"`
}

// Owner makes RepoGo Mic the default input while any phone plays into it:
// switched when the first mic starts, switched back after the last stops,
// so phones mixed into one mic never take it from each other.
type Owner struct {
	Inputs Inputs
	// Path is where the input RepoGo Mic replaced is saved.
	Path string

	mu   sync.Mutex
	live int
}

// Start counts one mic in, switching the default for the first.
func (o *Owner) Start() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.live++
	if o.live > 1 {
		return nil
	}
	return o.claim()
}

// Stop counts one mic out, switching back after the last.
func (o *Owner) Stop() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.live--
	if o.live > 0 {
		return nil
	}
	return o.release()
}

// Restore puts back the input a host that died with a mic on left RepoGo
// Mic in place of; a no-op while a mic is on, whose input is saved now.
func (o *Owner) Restore() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.live > 0 {
		return nil
	}
	return o.release()
}

// Leave takes RepoGo Mic off the default input whoever put it there, for
// removing the driver.
func (o *Owner) Leave() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if err := o.release(); err != nil {
		return err
	}
	if o.Inputs.Default() != RepoGoMicUID {
		return nil
	}
	back := fallback(o.Inputs.List(), "")
	if back == "" {
		return errNoInput
	}
	return o.Inputs.SetDefault(back)
}

// claim saves the default input, then makes RepoGo Mic the default. When it
// already is, nothing is saved: the user picked it, and it stays.
func (o *Owner) claim() error {
	current := o.Inputs.Default()
	if current == RepoGoMicUID {
		return nil
	}
	if err := apphome.WriteJSON(o.Path, saved{Previous: current}, 0o600); err != nil {
		return err
	}
	if err := o.Inputs.SetDefault(RepoGoMicUID); err != nil {
		os.Remove(o.Path)
		return err
	}
	return nil
}

// release puts back the saved input if RepoGo Mic is still the default: one
// picked since, by the user or by macOS (AirPods connecting), stays. A saved
// input that's gone gives way to the first hardware one, so the Mac is never
// left on a silent mic. A failed switch keeps the saved input for next time.
func (o *Owner) release() error {
	var s saved
	if found, err := apphome.ReadJSON(o.Path, &s); !found || err != nil {
		return err
	}
	if o.Inputs.Default() == RepoGoMicUID {
		back := fallback(o.Inputs.List(), s.Previous)
		if back == "" {
			os.Remove(o.Path) // nothing to go back to, now or later
			return errNoInput
		}
		if err := o.Inputs.SetDefault(back); err != nil {
			return err
		}
	}
	return os.Remove(o.Path)
}

// fallback is previous if it is still an input, else the first hardware
// input; "" when there is none.
func fallback(inputs []AudioInput, previous string) string {
	first := ""
	for _, input := range inputs {
		if input.UID == RepoGoMicUID {
			continue
		}
		if input.UID == previous {
			return previous
		}
		if first == "" && !input.Virtual {
			first = input.UID
		}
	}
	return first
}
