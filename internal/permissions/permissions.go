// Package permissions is the macOS privacy settings the host needs, and
// where the user turns them on. macOS names and places them differently by
// version, so the host writes the steps and the phones show them as sent.
package permissions

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/repogoapp/host/internal/release"
	"github.com/repogoapp/host/internal/syscmd"
)

// restartsItself is whether a Service restarts the host once a missing
// permission is granted.
var restartsItself atomic.Bool

// The apps macOS lists for a host: the CLI's release, kept in a hidden
// folder, and the desktop app, which ships the host inside RepoGo.app.
const (
	hostApp    = "RepoGo Host"
	desktopApp = "RepoGo"
)

// AppControl is the steps for letting the host control apps on this Mac,
// for what needs it, such as "Skydive" or "windows". The place
// comes first: a phone's notice shows only the first few lines.
func AppControl(what string) string {
	return appControl(syscmd.MacOSVersion(), bundle(), what) + restartNote()
}

// appControl's app is the app macOS lists for the host, "" for a bare binary.
func appControl(version, app, what string) string {
	who := owner(app)
	major, minor := parseVersion(version)
	switch {
	case major > 27 || major == 27 && minor >= 3:
		// 27.3 grants control app by app, from a list the user adds to.
		return fmt.Sprintf("On the Mac: System Settings › Privacy & Security › System & App Protection Override, "+
			"click +, choose %s under Recently Requested, and let it control %s.", who, what)
	case major == 27:
		return listed("Device Control and Data Access", who, what, app)
	default:
		return listed("Accessibility", who, what, app)
	}
}

// listed is the steps for a setting that lists apps with a switch each.
func listed(setting, who, what, app string) string {
	s := fmt.Sprintf("On the Mac: System Settings › Privacy & Security › %s, and turn on %s to control %s.",
		setting, who, what)
	switch app {
	case hostApp:
		// It lives in a hidden folder the + button's picker doesn't show.
		s += " Not listed? Click +, press ⌘⇧G and open ~/.repogo/" + hostApp + ".app."
	case desktopApp:
		s += " Not listed? Click + and choose " + desktopApp + " in Applications."
	}
	return s
}

// Owner is the app macOS lists for this host: RepoGo, RepoGo Host, or the
// app that started it from a shell.
func Owner() string { return owner(bundle()) }

// owner is the app macOS lists for the host, or for a bare binary what
// started it from a shell, which macOS holds responsible.
func owner(app string) string {
	if app != "" {
		return app
	}
	return "the app you started RepoGo from (such as Terminal)"
}

// restartNote says the host picks a grant up by itself, when it does
// (Service.Watch): a running host doesn't see one made after it started.
func restartNote() string {
	if !restartsItself.Load() {
		return ""
	}
	return " RepoGo restarts by itself once it's on."
}

// bundle is the app this host runs inside, which macOS names in System
// Settings: RepoGo Host, RepoGo, or "" for a bare binary.
func bundle() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	if strings.Contains(exe, "/"+hostApp+".app/Contents/MacOS/") {
		return hostApp
	}
	if release.DesktopApp(exe) != "" {
		return desktopApp
	}
	return ""
}

// parseVersion reads "27.3.1" as 27, 3; 0, 0 when unreadable.
func parseVersion(v string) (major, minor int) {
	parts := strings.SplitN(v, ".", 3)
	major, _ = strconv.Atoi(parts[0])
	if len(parts) > 1 {
		minor, _ = strconv.Atoi(parts[1])
	}
	return major, minor
}
