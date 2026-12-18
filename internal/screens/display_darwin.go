package screens

import (
	"context"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// A Mac streams its own display, read from Screen Sharing with the
// account's password.
const (
	hasOwnDisplay        = true
	displayNeedsPassword = true
)

// thisDisplay is the Mac's own screen, while Screen Sharing is on for the
// host to read it through.
func thisDisplay(ctx context.Context) (Screen, bool) {
	if !sharingOn(ctx) {
		return Screen{}, false
	}
	name, _ := run(ctx, "scutil", "--get", "ComputerName")
	version, _ := run(ctx, "sw_vers", "-productVersion")
	account, _ := user.Current()
	d := Screen{
		Kind: KindDisplay, Platform: PlatformMacOS, ID: DisplayID, Name: strings.TrimSpace(string(name)),
		OS: OS{Name: "macOS", Version: strings.TrimSpace(string(version))}, State: StateBooted, Form: FormDesktop,
	}
	if account != nil {
		d.User = account.Username
	}
	return d, true
}

// readyDisplay has nothing to get ready here: Screen Sharing shows what
// the Mac shows, its lock screen included, and turns a display on itself
// for a session when the lid is closed.
func readyDisplay(context.Context) error { return nil }

// displayScreenshot is the main display as macOS's screencapture sees it,
// the host holding Screen Recording.
func displayScreenshot(ctx context.Context) ([]byte, error) {
	dir, err := os.MkdirTemp("", "repogo-shot")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "display.jpg")
	if _, err := run(ctx, "screencapture", "-x", "-m", "-t", "jpg", file); err != nil {
		return nil, err
	}
	return os.ReadFile(file)
}

// sharingOn is whether Screen Sharing is on: its launchd service is loaded
// while the setting is on, and launchd starts it on demand. Asked of launchd
// rather than by connecting: every connection is a new viewer to Screen
// Sharing, and churning them makes it likelier to get stuck. Remembered for
// sharingFor, one look shared by callers that ask at once.
func sharingOn(ctx context.Context) bool {
	sharing.mu.Lock()
	defer sharing.mu.Unlock()
	if time.Since(sharing.at) < sharingFor {
		return sharing.on
	}
	// Its own deadline: a caller that goes mustn't leave "off" remembered.
	look, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	on := exec.CommandContext(look, "launchctl", "print", "system/com.apple.screensharing").Run() == nil
	if look.Err() != nil {
		// No answer in time: not one to remember.
		return sharing.on
	}
	sharing.on, sharing.at = on, time.Now()
	return on
}

const sharingFor = 30 * time.Second

var sharing struct {
	mu sync.Mutex
	on bool
	at time.Time
}
