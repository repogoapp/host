package power

import (
	"context"
	"errors"
	"os/exec"
	"runtime"
	"strings"
	"sync"

	"github.com/repogoapp/host/internal/errkind"
)

// The lid hold's states, as KeepAwake names them.
const (
	StateUnsupported = "unsupported" // not a Mac, or one with no lid to close
	StateOff         = "off"
	StateOn          = "on"
)

// KeepAwake is whether this Mac stays awake with its lid closed while a device is paired.
type KeepAwake struct {
	State string `json:"state"`
}

var (
	// ErrCanceled is the password dialog closed without a password. Desktop
	// apps know a cancel by this text and show no error for it.
	ErrCanceled = errkind.New(errkind.Denied, "the password dialog was canceled")
	errNoLid    = errkind.New(errkind.Unavailable, "this machine has no lid to close")
	errAsking   = errkind.New(errkind.Unavailable, "the password dialog is already open")
)

var asking sync.Mutex

// ReadKeepAwake reports the lid hold. A Mac with no battery has no lid.
func ReadKeepAwake(ctx context.Context) (KeepAwake, error) {
	sys := newSystem()
	if sys == nil {
		return KeepAwake{State: StateUnsupported}, nil
	}
	return readKeepAwake(ctx, sys)
}

func readKeepAwake(ctx context.Context, sys system) (KeepAwake, error) {
	b, err := sys.battery(ctx)
	switch {
	case err != nil:
		return KeepAwake{}, err
	case !b.Present:
		return KeepAwake{State: StateUnsupported}, nil
	case sys.lidAllowed():
		return KeepAwake{State: StateOn}, nil
	}
	return KeepAwake{State: StateOff}, nil
}

// SetKeepAwake turns the lid hold on or off from the desktop app, asking for
// the password in macOS's dialog.
func SetKeepAwake(ctx context.Context, on bool) (KeepAwake, error) {
	if !asking.TryLock() {
		return KeepAwake{}, errAsking
	}
	defer asking.Unlock()
	now, err := ReadKeepAwake(ctx)
	if err != nil {
		return KeepAwake{}, err
	}
	if now.State == StateUnsupported {
		return KeepAwake{}, errNoLid
	}
	if (now.State == StateOn) == on {
		return now, nil
	}
	change, prompt := Enable, "RepoGo wants to keep this Mac awake with its lid closed."
	if !on {
		change, prompt = Disable, "RepoGo wants to let this Mac sleep when its lid closes."
	}
	if err := change(ctx, dialog(prompt)); err != nil {
		if errors.Is(err, ErrCanceled) {
			return KeepAwake{}, ErrCanceled
		}
		return KeepAwake{}, err
	}
	return ReadKeepAwake(ctx)
}

// dialogScript runs its second argument on as a shell command, each quoted
// by AppleScript, under a password dialog that shows the first.
const dialogScript = `on run argv
	set command to "/bin/sh -c"
	repeat with arg in rest of argv
		set command to command & " " & quoted form of (arg as text)
	end repeat
	do shell script command with prompt (item 1 of argv) with administrator privileges
end run`

// dialog asks for the password in macOS's administrator dialog, showing prompt.
func dialog(prompt string) AsRoot {
	return func(ctx context.Context, script string, args ...string) error {
		if runtime.GOOS != "darwin" {
			return errMacOnly
		}
		argv := append([]string{"-e", dialogScript, prompt, script, "sh"}, args...)
		out, err := exec.CommandContext(ctx, "/usr/bin/osascript", argv...).CombinedOutput()
		return dialogError(string(out), err)
	}
}

// dialogError reads osascript's failure; -128 is AppleScript's user cancel.
func dialogError(out string, err error) error {
	switch out = strings.TrimSpace(out); {
	case err == nil:
		return nil
	case strings.HasSuffix(out, "(-128)"):
		return ErrCanceled
	case out != "":
		return errors.New(out)
	}
	return err
}
