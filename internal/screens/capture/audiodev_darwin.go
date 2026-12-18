//go:build darwin && cgo

package capture

/*
#cgo LDFLAGS: -framework CoreAudio -framework CoreFoundation
#include <stdlib.h>
#include "audiodev_darwin.h"
*/
import "C"

import (
	"fmt"
	"strings"
	"sync"
	"unsafe"

	"github.com/repogoapp/host/internal/apphome"
)

// macInputs is this Mac's inputs, through Core Audio.
type macInputs struct{}

func (macInputs) Default() string {
	var uid [512]C.char
	if C.audiodev_default_input(&uid[0], C.int(len(uid))) == 0 {
		return ""
	}
	return C.GoString(&uid[0])
}

func (macInputs) SetDefault(uid string) error {
	c := C.CString(uid)
	defer C.free(unsafe.Pointer(c))
	if status := C.audiodev_set_default_input(c); status != 0 {
		return fmt.Errorf("couldn't make %s the default input (%d)", uid, int(status))
	}
	return nil
}

func (macInputs) List() []AudioInput {
	var out [8192]C.char
	if C.audiodev_inputs(&out[0], C.int(len(out))) == 0 {
		return nil
	}
	var inputs []AudioInput
	for _, line := range strings.Split(C.GoString(&out[0]), "\n") {
		if len(line) > 1 {
			inputs = append(inputs, AudioInput{UID: line[1:], Virtual: line[0] == 'v'})
		}
	}
	return inputs
}

// HasDevice reports whether a device with this UID exists, hidden or not.
func HasDevice(uid string) bool {
	c := C.CString(uid)
	defer C.free(unsafe.Pointer(c))
	return C.audiodev_find(c) != C.kAudioObjectUnknown
}

// repoGoMic is the host's one owner of the Mac's default input, over every
// stream's mic.
var repoGoMic = sync.OnceValues(func() (*Owner, error) {
	path, err := apphome.Path("repogo-mic-default-input.json")
	return &Owner{Inputs: macInputs{}, Path: path}, err
})

func withOwner(do func(*Owner) error) error {
	o, err := repoGoMic()
	if err != nil {
		return err
	}
	return do(o)
}

// StartRepoGoMic counts a phone's mic into RepoGo Mic, making it the
// default input for the first.
func StartRepoGoMic() error { return withOwner((*Owner).Start) }

// StopRepoGoMic counts one out, switching back after the last.
func StopRepoGoMic() error { return withOwner((*Owner).Stop) }

// RestoreDefaultInput puts back the input a host that died with a mic on
// left RepoGo Mic in place of.
func RestoreDefaultInput() error { return withOwner((*Owner).Restore) }

// LeaveRepoGoMic takes RepoGo Mic off the default input, for removing the
// driver.
func LeaveRepoGoMic() error { return withOwner((*Owner).Leave) }

// ReadAudioOutput probes whether Core Audio still answers.
func ReadAudioOutput() { C.audiodev_read_output() }
