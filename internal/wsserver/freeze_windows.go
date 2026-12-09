package wsserver

import "os"

// freezeSignal is nil on Windows, which has no SIGUSR2: the hook stays off.
var freezeSignal os.Signal
