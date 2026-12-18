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
// read from in until it closes: into RepoGo Mic when feedUID is
// available, else as the device uid named name (macOS 14.2 and later).
func RunMic(in, out *os.File, uid, name, feedUID string) error {
	cUID, cName, cFeed := C.CString(uid), C.CString(name), C.CString(feedUID)
	defer C.free(unsafe.Pointer(cUID))
	defer C.free(unsafe.Pointer(cName))
	defer C.free(unsafe.Pointer(cFeed))
	lock, err := lockAudio()
	if err != nil {
		return err
	}
	defer lock.Close()
	var why [256]C.char
	if C.miccap_run(C.int(lock.Fd()), C.int(in.Fd()), C.int(out.Fd()), cUID, cName, cFeed, &why[0], C.int(len(why))) != 0 {
		return errors.New(C.GoString(&why[0]))
	}
	return nil
}

// RemoveMicDevices removes every phone mic device: run when the host
// starts, before any mic of its own, for what a killed run left.
func RemoveMicDevices() error {
	lock, err := lockAudio()
	if err != nil {
		return err
	}
	defer lock.Close()
	prefix := C.CString(MicDevicePrefix)
	defer C.free(unsafe.Pointer(prefix))
	C.miccap_remove(prefix)
	return nil
}
