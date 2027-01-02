//go:build darwin && cgo

package capture

/*
#cgo CFLAGS: -fobjc-arc
#cgo LDFLAGS: -framework AppKit -framework Foundation -framework CoreGraphics -framework CoreMedia -framework CoreVideo -framework VideoToolbox -framework IOSurface -framework IOKit -framework Carbon -framework Accelerate
#include <stdlib.h>
#include "simcap_darwin.h"
#include "simax_darwin.h"
*/
import "C"

import (
	"errors"
	"os"
	"unsafe"
)

func start(developerDir, udid string, universal bool, share string, out *os.File) error {
	if share != "" {
		to := C.CString(share)
		defer C.free(unsafe.Pointer(to))
		C.simcap_share(to)
	}
	_, err := open(developerDir, udid, universal, false, out)
	return err
}

func selectSimulator(developerDir, udid string, id int, universal bool) error {
	dir, target := C.CString(developerDir), C.CString(udid)
	defer C.free(unsafe.Pointer(dir))
	defer C.free(unsafe.Pointer(target))
	var why [256]C.char
	var u C.int
	if universal {
		u = 1
	}
	if C.simcap_select(dir, target, C.int(id), u, &why[0], C.int(len(why))) != 0 {
		return errors.New(C.GoString(&why[0]))
	}
	return nil
}

// startInput is stuck, with why, when everything but touches and keys works:
// the simulator stopped answering for those.
func startInput(developerDir, udid string, universal bool, out *os.File) (stuck, err error) {
	code, err := open(developerDir, udid, universal, true, out)
	if code == C.SIMCAP_INPUT_STUCK {
		return err, nil
	}
	return nil, err
}

// open starts simcap on udid, for its input or its screen.
func open(developerDir, udid string, universal, input bool, out *os.File) (code C.int, err error) {
	cDir, cUDID := C.CString(developerDir), C.CString(udid)
	defer C.free(unsafe.Pointer(cDir))
	defer C.free(unsafe.Pointer(cUDID))
	u := C.int(0)
	if universal {
		u = 1
	}
	var why [256]C.char
	if input {
		code = C.simcap_input_start(cDir, cUDID, u, C.int(out.Fd()), &why[0], C.int(len(why)))
	} else {
		code = C.simcap_start(cDir, cUDID, u, C.int(out.Fd()), &why[0], C.int(len(why)))
	}
	if code != 0 {
		err = errors.New(C.GoString(&why[0]))
	}
	return code, err
}

func touch(phase int, x, y float64) { C.simcap_touch(C.int(phase), C.double(x), C.double(y)) }

func button(source, holdMS int) { C.simcap_button(C.int(source), C.int(holdMS)) }

func crown(delta float64) bool { return C.simcap_crown(C.double(delta)) == 0 }

func hid(page, usage int) { C.simcap_hid(C.int(page), C.int(usage)) }

func serviceButton(page, usage, holdMS int) bool {
	return C.simcap_service_button(C.int(page), C.int(usage), C.int(holdMS)) == 0
}

func key(usage int, down bool) {
	d := 0
	if down {
		d = 1
	}
	C.simcap_key(C.int(usage), C.int(d))
}

func rotate(orientation int) bool { return C.simcap_rotate(C.int(orientation)) == 0 }

func video() { C.simcap_video() }

func memoryWarning() { C.simcap_memory_warning() }

func onscreenKeyboard(on bool) bool {
	v := 0
	if on {
		v = 1
	}
	return C.simcap_onscreen_keyboard(C.int(v)) == 0
}

func fold(pose string) bool {
	p := C.CString(pose)
	defer C.free(unsafe.Pointer(p))
	return C.simcap_fold(p) == 0
}

func tell(message []byte) {
	if len(message) == 0 {
		return
	}
	C.simcap_tell((*C.char)(unsafe.Pointer(&message[0])), C.int(len(message)))
}

func keyframe() { C.simcap_keyframe() }

func turn(turns int) { C.simcap_turn(C.int(turns)) }

func currentTurn() int { return int(C.simcap_current_turn()) }

// pace passes the host's pacer on to the encoder: frames it may make now,
// or a new bitrate (Input.Credit, Input.Bitrate).
func pace(in Input) {
	if in.Credit > 0 {
		C.simcap_credit(C.int(in.Credit))
	}
	if in.Bitrate > 0 {
		C.simcap_bitrate(C.int(in.Bitrate))
	}
}

func caDebug(name string, on bool) {
	n := C.CString(name)
	defer C.free(unsafe.Pointer(n))
	enabled := 0
	if on {
		enabled = 1
	}
	C.simcap_ca_debug(n, C.int(enabled))
}

// elements is what's on the screen as simax_elements' JSON, sized as the
// frames are turned.
func elements() []byte {
	answer := C.simax_elements(C.simcap_active_screen(), C.int(turns.Load()%2))
	if answer == nil {
		return nil
	}
	defer C.free(unsafe.Pointer(answer))
	return []byte(C.GoString(answer))
}

func stop() { C.simcap_stop() }
