//go:build unix

// Package filelock holds a whole file's exclusive lock across processes:
// flock on Unix, LockFileEx on Windows.
package filelock

import (
	"errors"
	"os"
	"syscall"
)

// Lock takes f's exclusive lock, waiting for it, as Codex's flock does.
func Lock(f *os.File) error { return syscall.Flock(int(f.Fd()), syscall.LOCK_EX) }

// TryLock takes f's exclusive lock if it is free; held is true when
// another process has it.
func TryLock(f *os.File) (held bool, err error) {
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, err
	}
	return false, err
}

func Unlock(f *os.File) { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }
