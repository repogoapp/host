//go:build darwin && cgo

package capture

/*
#include "audiolock_darwin.h"
*/
import "C"

import (
	"os"
	"path/filepath"
)

// Hosts with different state directories still share one coreaudiod.
// Never unlink this file: an orphan may have its inode open for teardown.
func lockAudio() (*os.File, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "app.repogo.audio.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if rc, err := C.audio_lock(C.int(f.Fd())); rc != 0 {
		f.Close()
		return nil, err
	}
	return f, nil
}
