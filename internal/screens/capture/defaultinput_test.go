package capture

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// fakeInputs is a Mac's inputs, with the default as a field.
type fakeInputs struct {
	current string
	inputs  []AudioInput
	fail    bool
}

func (f *fakeInputs) Default() string    { return f.current }
func (f *fakeInputs) List() []AudioInput { return f.inputs }
func (f *fakeInputs) SetDefault(uid string) error {
	if f.fail {
		return errors.New("refused")
	}
	f.current = uid
	return nil
}

// owner is a Mac whose default input is current, with RepoGo Mic installed.
func owner(t *testing.T, current string) (*Owner, *fakeInputs) {
	in := &fakeInputs{current: current, inputs: []AudioInput{
		{UID: "BlackHole", Virtual: true}, {UID: "BuiltIn"}, {UID: "AirPods"}, {UID: RepoGoMicUID, Virtual: true},
	}}
	return &Owner{Inputs: in, Path: filepath.Join(t.TempDir(), "saved.json")}, in
}

func (o *Owner) saved() bool {
	_, err := os.Stat(o.Path)
	return err == nil
}

func TestAMicSwitchesTheDefaultAndBack(t *testing.T) {
	o, in := owner(t, "AirPods")
	if err := o.Start(); err != nil || in.current != RepoGoMicUID || !o.saved() {
		t.Fatalf("start: %v, default %q", err, in.current)
	}
	if err := o.Stop(); err != nil || in.current != "AirPods" || o.saved() {
		t.Fatalf("stop: %v, default %q, saved %v", err, in.current, o.saved())
	}
}

// With two phones' mics on, the first to stop leaves RepoGo Mic the default.
func TestTheLastMicSwitchesBack(t *testing.T) {
	o, in := owner(t, "AirPods")
	o.Start()
	o.Start()
	o.Stop()
	if in.current != RepoGoMicUID {
		t.Fatalf("after one stop: %q", in.current)
	}
	o.Stop()
	if in.current != "AirPods" {
		t.Fatalf("after the last: %q", in.current)
	}
}

// RepoGo Mic already the default is the user's pick, and stays.
func TestRepoGoMicPickedByTheUserStays(t *testing.T) {
	o, in := owner(t, RepoGoMicUID)
	o.Start()
	if o.saved() {
		t.Fatal("an input was saved")
	}
	if err := o.Stop(); err != nil || in.current != RepoGoMicUID {
		t.Fatalf("%v, default %q", err, in.current)
	}
}

// An input picked while the mic was on, by the user or by macOS, stays.
func TestANewPickStays(t *testing.T) {
	o, in := owner(t, "AirPods")
	o.Start()
	in.current = "BuiltIn"
	if err := o.Stop(); err != nil || in.current != "BuiltIn" || o.saved() {
		t.Fatalf("%v, default %q", err, in.current)
	}
}

// A saved input that's gone gives way to hardware, never a virtual device;
// with no input at all, nothing is kept to retry.
func TestAGoneInputFallsBackToHardware(t *testing.T) {
	o, in := owner(t, "AirPods")
	o.Start()
	in.inputs = []AudioInput{{UID: "BlackHole", Virtual: true}, {UID: RepoGoMicUID, Virtual: true}, {UID: "BuiltIn"}}
	if err := o.Stop(); err != nil || in.current != "BuiltIn" {
		t.Fatalf("%v, default %q", err, in.current)
	}
	o.Start()
	in.inputs = []AudioInput{{UID: RepoGoMicUID, Virtual: true}}
	if err := o.Stop(); !errors.Is(err, errNoInput) || o.saved() {
		t.Fatalf("no input: %v, saved %v", err, o.saved())
	}
}

// A switch back that fails keeps the saved input, for the next start.
func TestAFailedSwitchBackKeepsTheSavedInput(t *testing.T) {
	o, in := owner(t, "AirPods")
	o.Start()
	in.fail = true
	if err := o.Stop(); err == nil || !o.saved() {
		t.Fatalf("%v, saved %v", err, o.saved())
	}
	in.fail = false
	if err := o.Restore(); err != nil || in.current != "AirPods" || o.saved() {
		t.Fatalf("restore: %v, default %q", err, in.current)
	}
}

func TestAFailedSwitchSavesNothing(t *testing.T) {
	o, in := owner(t, "AirPods")
	in.fail = true
	if err := o.Start(); err == nil || o.saved() {
		t.Fatalf("%v, saved %v", err, o.saved())
	}
}

// Restoring at start-up never undoes a mic that's already on.
func TestRestoreLeavesALiveMic(t *testing.T) {
	o, in := owner(t, "AirPods")
	o.Start()
	if err := o.Restore(); err != nil || in.current != RepoGoMicUID || !o.saved() {
		t.Fatalf("%v, default %q", err, in.current)
	}
}

// Leave moves off RepoGo Mic even when the user picked it.
func TestLeaveMovesOffRepoGoMic(t *testing.T) {
	o, in := owner(t, RepoGoMicUID)
	if err := o.Leave(); err != nil || in.current != "BuiltIn" {
		t.Fatalf("%v, default %q", err, in.current)
	}
}
