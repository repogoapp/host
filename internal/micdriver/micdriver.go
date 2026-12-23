// Package micdriver installs and removes RepoGo Mic, the Core Audio driver
// that lets a phone's mic be a Mac's default input (`repogo voice` and the
// desktop app's Voice apps page). The driver ships inside RepoGo Host.app;
// installing copies it where Core Audio loads drivers from, which needs the
// user's password: at a terminal through sudo, and from the desktop app in
// macOS's Installer, with the signed package that ships beside the driver.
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

	"github.com/repogoapp/host/internal/errkind"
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
	// RepoGo Host.app keeps it beside MacOS/repogo; the desktop app's
	// Resources holds both bin/repogo and the driver.
	p := filepath.Join(filepath.Dir(exe), "..", "Resources", "RepoGoMic.driver")
	if app := release.DesktopApp(exe); app != "" {
		p = filepath.Join(app, "Contents", "Resources", "RepoGoMic.driver")
	}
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

// The driver's states, as State names them.
const (
	StateUnbundled    = "unbundled"     // not installed, and this host ships none
	StateNotInstalled = "not_installed" // this host can install it
	StateRestart      = "restart"       // installed, Core Audio hasn't loaded it
	StateUpdate       = "update"        // this host ships a newer build
	StateReady        = "ready"
)

// State is the one thing to say or do about the driver.
func (s Status) State() string {
	switch {
	case !s.Present && s.Bundled == "":
		return StateUnbundled
	case !s.Present:
		return StateNotInstalled
	case !s.Loaded:
		return StateRestart
	case s.Newer():
		return StateUpdate
	}
	return StateReady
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

// Install puts the bundled driver in place, asking for the user's password at
// the terminal, and waits for Core Audio to show RepoGo Mic.
func Install(ctx context.Context) error {
	bundle, err := Bundled()
	if err != nil {
		return err
	}
	want := requirement
	if release.IsDev() {
		want = "" // signed ad hoc by scripts/build-mic-driver.sh
	}
	if err := terminal(ctx, installScript, bundle, Installed, want); err != nil {
		return errors.New("RepoGo Mic wasn't installed: " + err.Error())
	}
	return waitLoaded(ctx)
}

// Remove takes RepoGo Mic off the default input, then removes the driver.
// A default input that can't be changed back is reported, not fatal.
func Remove(ctx context.Context) (leftDefault error, err error) {
	leftDefault = capture.LeaveRepoGoMic()
	if err := terminal(ctx, removeScript, Installed); err != nil {
		return leftDefault, errors.New("RepoGo Mic wasn't removed: " + err.Error())
	}
	return leftDefault, nil
}

// terminal runs script as root through sudo, asking for the user's password
// at the terminal. -k uses no earlier sudo and leaves none behind for later ones.
func terminal(ctx context.Context, script string, args ...string) error {
	cmd := exec.CommandContext(ctx, "/usr/bin/sudo", append([]string{"-k", "/bin/sh", "-c", script, "sh"}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// ErrCanceled is Installer closed before it installed RepoGo Mic. Shipped
// desktop apps know a cancel by this text and show no error for it.
var ErrCanceled = errkind.New(errkind.Denied, "the password dialog was canceled")

// Installer opens RepoGo Mic's package in macOS's Installer, for a host
// someone uses from the desktop app, and returns once Core Audio has the
// driver or Installer closes. An administrator script would ask for the same
// password, but under a warning that Apple can't verify it.
func Installer(ctx context.Context) error {
	driver, err := Bundled()
	if err != nil {
		return err
	}
	// A copy: Installer offers to trash the package it installed, and the
	// shipped one is part of the app's signature.
	dir, err := os.MkdirTemp("", "repogo-mic-")
	if err != nil {
		return err
	}
	pkg := filepath.Join(dir, "RepoGo Mic.pkg")
	shipped, err := os.ReadFile(filepath.Join(filepath.Dir(driver), "RepoGoMic.pkg"))
	if err == nil {
		err = os.WriteFile(pkg, shipped, 0o600)
	}
	if err != nil {
		os.RemoveAll(dir)
		return errors.New("this host has no RepoGo Mic installer: " + err.Error())
	}
	// -W returns when this Installer (-n) quits, whether or not it installed.
	cmd := exec.Command("/usr/bin/open", "-n", "-W", "-a", "Installer", pkg)
	if err := cmd.Start(); err != nil {
		os.RemoveAll(dir)
		return err
	}
	closed := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		os.RemoveAll(dir)
		close(closed)
	}()
	for {
		if Read().State() == StateReady {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-closed:
			// Core Audio may still be starting again.
			if _, err := os.Stat(Installed); err != nil || Version(Installed) != Version(driver) {
				return ErrCanceled
			}
			return waitLoaded(ctx)
		case <-time.After(300 * time.Millisecond):
		}
	}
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
