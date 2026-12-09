//go:build !windows

package wsserver

import (
	"os"
	"syscall"
)

// freezeSignal is what freezes the sockets when the test hook is on.
var freezeSignal os.Signal = syscall.SIGUSR2
