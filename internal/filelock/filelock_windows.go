package filelock

import (
	"errors"
	"os"

	win "golang.org/x/sys/windows"
)

// The whole file, as Codex locks it on Windows (LockFileEx over every byte).
const allBytes = ^uint32(0)

// Lock takes f's exclusive lock, waiting for it.
func Lock(f *os.File) error {
	return win.LockFileEx(win.Handle(f.Fd()), win.LOCKFILE_EXCLUSIVE_LOCK, 0, allBytes, allBytes, &win.Overlapped{})
}

// TryLock takes f's exclusive lock if it is free; held is true when
// another process has it.
func TryLock(f *os.File) (held bool, err error) {
	err = win.LockFileEx(win.Handle(f.Fd()),
		win.LOCKFILE_EXCLUSIVE_LOCK|win.LOCKFILE_FAIL_IMMEDIATELY, 0, allBytes, allBytes, &win.Overlapped{})
	if errors.Is(err, win.ERROR_LOCK_VIOLATION) || errors.Is(err, win.ERROR_IO_PENDING) {
		return true, err
	}
	return false, err
}

func Unlock(f *os.File) {
	_ = win.UnlockFileEx(win.Handle(f.Fd()), 0, allBytes, allBytes, &win.Overlapped{})
}
