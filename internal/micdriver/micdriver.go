// Package micdriver installs and removes RepoGo Mic, the Core Audio driver
// that lets a phone's mic be a Mac's default input (`repogo voice`). The
// driver ships inside RepoGo Host.app; installing copies it where Core Audio
// loads drivers from, which needs the user's password.
package micdriver

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"time"

	"github.com/repogoapp/host/internal/release"
	"github.com/repogoapp/host/internal/screens/capture"
)

// Installed is where Core Audio loads the driver from; it reads no other
// folder, so installing needs root.
const Installed = "/Library/Audio/Plug-Ins/HAL/RepoGoMic.driver"

// driverEnv points a development build at a driver to install
// (scripts/build-mic-driver.sh); a release ignores it.
const driverEnv = "REPOGO_MIC_DRIVER"

// requirement is what a release's driver must be signed as, checked as
// root on the copy about to be installed: RepoGo's Developer ID.
const requirement = `anchor apple generic and identifier "app.repogo.mic" and certificate leaf[subject.OU] = "6PMNSK49JQ"`

// Bundled is the driver this host ships, in the app's Resources; a
// development build takes $REPOGO_MIC_DRIVER.
func Bundled() (string, error) {
	if p := os.Getenv(driverEnv); p != "" && release.IsDev() {
		return p, nil
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	p := filepath.Join(filepath.Dir(exe), "..", "Resources", "RepoGoMic.driver")
	if info, err := os.Stat(p); err != nil || !info.IsDir() {
		return "", errors.New("this host has no RepoGo Mic driver; update with repogo update")
	}
	return filepath.Clean(p), nil
}

// Version is a driver bundle's build, "" when it has none.
func Version(bundle string) string {
	plist, err := os.ReadFile(filepath.Join(bundle, "Contents", "Info.plist"))
	if err != nil {
		return ""
	}
	if m := bundleVersion.FindSubmatch(plist); m != nil {
		return string(m[1])
	}
	return ""
}

var bundleVersion = regexp.MustCompile(`<key>CFBundleVersion</key>\s*<string>([^<]*)</string>`)

// Status is what `repogo voice` reports.
type Status struct {
	// Present is whether a driver is installed; Installed is its build,
	// "" when it has none.
	Present   bool
	Installed string
	// Bundled is the build this host ships, "" when it ships none.
	Bundled string
	// Loaded is whether Core Audio has RepoGo Mic now.
	Loaded bool
}

// Newer reports whether the bundled driver is a later build than the one
// installed: builds are whole numbers, and one that isn't is never newer.
func (s Status) Newer() bool {
	bundled, err := strconv.Atoi(s.Bundled)
	if err != nil {
		return false
	}
	installed, err := strconv.Atoi(s.Installed)
	return err != nil || bundled > installed
}

// Read reports the driver's state.
func Read() Status {
	var s Status
	if _, err := os.Stat(Installed); err == nil {
		s.Present, s.Installed = true, Version(Installed)
	}
	if b, err := Bundled(); err == nil {
		s.Bundled = Version(b)
	}
	s.Loaded = capture.HasDevice(capture.RepoGoMicUID)
	return s
}

// installScript copies the driver in as root, checks the root-owned copy is
// signed as $3 says (unless empty, for a development build), swaps it in,
// and restarts Core Audio, which only looks for drivers as it starts;
// kickstart fails on macOS 14.4 and later, and launchd restarts a kill.
const installScript = `set -e
dest=$2
/bin/rm -rf "$dest.new"
/usr/bin/ditto "$1" "$dest.new"
/usr/sbin/chown -R root:wheel "$dest.new"
/bin/chmod -R go-w "$dest.new"
if [ -n "$3" ] && ! /usr/bin/codesign --verify --strict -R="$3" "$dest.new"; then
  /bin/rm -rf "$dest.new"
  echo "RepoGo Mic isn't signed by RepoGo; not installed." >&2
  exit 1
fi
/usr/bin/xattr -dr com.apple.quarantine "$dest.new" 2>/dev/null || true
/bin/rm -rf "$dest"
/bin/mv "$dest.new" "$dest"
if /usr/bin/pgrep -x coreaudiod >/dev/null; then /usr/bin/killall coreaudiod; fi`

const removeScript = `set -e
/bin/rm -rf "$1"
if /usr/bin/pgrep -x coreaudiod >/dev/null; then /usr/bin/killall coreaudiod; fi`

// Install puts the bundled driver in place, asking for the user's password
// through sudo, and waits for Core Audio to show RepoGo Mic.
func Install(ctx context.Context) error {
	bundle, err := Bundled()
	if err != nil {
		return err
	}
	want := requirement
	if release.IsDev() {
		want = "" // signed ad hoc by scripts/build-mic-driver.sh
	}
	if err := sudo(ctx, installScript, bundle, Installed, want); err != nil {
		return errors.New("RepoGo Mic wasn't installed: " + err.Error())
	}
	return waitLoaded(ctx)
}

// Remove takes RepoGo Mic off the default input, then removes the driver.
// A default input that can't be changed back is reported, not fatal.
func Remove(ctx context.Context) (leftDefault error, err error) {
	leftDefault = capture.LeaveRepoGoMic()
	if err := sudo(ctx, removeScript, Installed); err != nil {
		return leftDefault, errors.New("RepoGo Mic wasn't removed: " + err.Error())
	}
	return leftDefault, nil
}

// sudo runs script as root, asking for the user's password at the
// terminal. -k uses no earlier sudo and leaves none behind for later ones.
func sudo(ctx context.Context, script string, args ...string) error {
	cmd := exec.CommandContext(ctx, "/usr/bin/sudo", append([]string{"-k", "/bin/sh", "-c", script, "sh"}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// waitLoaded waits for Core Audio to load RepoGo Mic after its restart.
func waitLoaded(ctx context.Context) error {
	deadline := time.Now().Add(15 * time.Second)
	for !capture.HasDevice(capture.RepoGoMicUID) {
		if time.Now().After(deadline) {
			return errors.New("RepoGo Mic is installed, but Core Audio hasn't loaded it yet; restart the Mac to finish")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	return nil
}
