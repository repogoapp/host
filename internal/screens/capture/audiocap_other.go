//go:build !(darwin && cgo)

package capture

import (
	"errors"
	"os"
)

// RunAudio needs macOS.
func RunAudio(*os.File, *os.File, bool, string) error {
	return errors.New("sound from the screen needs macOS")
}
