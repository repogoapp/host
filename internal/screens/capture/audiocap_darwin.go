//go:build darwin && cgo

package capture

/*
#cgo LDFLAGS: -framework CoreAudio -framework AudioToolbox
#include <stdlib.h>
#include "audiocap_darwin.h"
*/
import "C"

import (
	"errors"
	"os"
	"unsafe"
)

// RunAudio streams AAC until in closes. Each line replaces the initial
// JSON list of excluded PIDs, so a phone needn't hear its own mic.
// Requires macOS 14.2 or later and permission to record system audio,
// which macOS asks for on first use.
func RunAudio(in, out *os.File, mute bool, exclude string) error {
	pids := C.CString(exclude)
	defer C.free(unsafe.Pointer(pids))
	m := 0
	if mute {
		m = 1
	}
	lock, err := lockAudio()
	if err != nil {
		return err
	}
	defer lock.Close()
	var why [256]C.char
	if C.audiocap_run(C.int(lock.Fd()), C.int(in.Fd()), C.int(out.Fd()), C.int(m), pids, &why[0], C.int(len(why))) != 0 {
		return errors.New(C.GoString(&why[0]))
	}
	return nil
}
