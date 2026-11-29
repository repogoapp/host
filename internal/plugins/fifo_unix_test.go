//go:build unix

package plugins

import (
	"syscall"
	"testing"
)

// mkfifo makes a named pipe, which blocks a reader until a writer comes.
func mkfifo(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Fatal(err)
	}
}
