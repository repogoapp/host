//go:build darwin && cgo

package capture

/*
#cgo LDFLAGS: -framework CoreAudio -framework AudioToolbox
#include <stdlib.h>
#include "miccap_darwin.h"
*/
import "C"

import (
	"errors"
	"os"
	"unsafe"
)

// MicDevicePrefix starts every phone mic device's ID.
const MicDevicePrefix = "app.repogo.iphone-mic"

// RunMic makes a phone's microphone an input on this Mac, playing the PCM
// read from in until it closes: into RepoGo Mic when its driver is
// installed, else as the device uid named name (macOS 14.2 and later).
func RunMic(in, out *os.File, uid, name string) error {
	cUID, cName, cFeed := C.CString(uid), C.CString(name), C.CString(RepoGoMicFeedUID)
	defer C.free(unsafe.Pointer(cUID))
	defer C.free(unsafe.Pointer(cName))
	defer C.free(unsafe.Pointer(cFeed))
	var why [256]C.char
	if C.miccap_run(C.int(in.Fd()), C.int(out.Fd()), cUID, cName, cFeed, &why[0], C.int(len(why))) != 0 {
		return errors.New(C.GoString(&why[0]))
	}
	return nil
}

// RemoveMicDevices removes every phone mic device: run when the host
// starts, before any mic of its own, for what a killed run left.
func RemoveMicDevices() {
	prefix := C.CString(MicDevicePrefix)
	defer C.free(unsafe.Pointer(prefix))
	C.miccap_remove(prefix)
}
