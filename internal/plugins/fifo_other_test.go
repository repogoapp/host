//go:build !unix

package plugins

import "testing"

// mkfifo makes nothing where there are no named pipes.
func mkfifo(*testing.T, string) {}
