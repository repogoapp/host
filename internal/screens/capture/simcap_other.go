//go:build !(darwin && cgo)

package capture

import (
	"context"
	"errors"
	"io"
	"os"
)

var errNeedsMac = errors.New("simulator capture needs macOS")

func start(string, string, bool, string, *os.File) error { return errNeedsMac }

func selectSimulator(string, string, int, bool) error { return errNeedsMac }

func startInput(string, string, bool, *os.File) (stuck, err error) { return nil, errNeedsMac }

func touch(int, float64, float64) {}
func button(int, int)             {}
func hid(int, int)                {}
func crown(float64) bool          { return false }
func key(int, bool)               {}
func rotate(int) bool             { return false }
func memoryWarning()              {}
func onscreenKeyboard(bool) bool  { return false }
func fold(string) bool            { return false }
func tell([]byte)                 {}
func keyframe()                   {}
func video()                      {}
func turn(int)                    {}
func currentTurn() int            { return 0 }
func pace(Input)                  {}
func caDebug(string, bool)        {}
func stop()                       {}
func elements() []byte            { return nil }

func serviceButton(int, int, int) bool { return false }

// RunAndroid needs macOS, for its encoder.
func RunAndroid(context.Context, int, string, *os.File, io.Reader) error {
	return errors.New("emulator capture needs macOS")
}
