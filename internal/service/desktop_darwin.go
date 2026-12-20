package service

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/repogoapp/host/internal/release"
)

// DesktopEnvironment readies a host the desktop app's login item started.
// That job's plist ships inside the signed app, so unlike the one the CLI
// writes it can't name this user's home, log file or shell PATH: the host
// sets them itself, before it logs a line. Anything else is left alone.
func DesktopEnvironment(ctx context.Context) error {
	if !Supervised() {
		return nil
	}
	exe, err := os.Executable()
	if err != nil || release.DesktopApp(exe) == "" {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if err := os.Chdir(home); err != nil {
		return err
	}
	log := filepath.Join(home, "Library/Logs/repogo/host.log")
	if err := os.MkdirAll(filepath.Dir(log), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(log, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	// Stdout and stderr become the log, as StandardOutPath makes them for
	// the CLI's job; children inherit it too.
	for _, fd := range []int{1, 2} {
		if err := syscall.Dup2(int(f.Fd()), fd); err != nil {
			return err
		}
	}
	// launchd gives a job only the system's PATH; agents and Node live in
	// the user's, which their login shell sets.
	if path, err := shellPath(ctx); err == nil && path != "" {
		os.Setenv("PATH", path)
	} else {
		os.Stderr.WriteString("repogo: the login shell's PATH is unavailable; agents may not be found\n")
	}
	return nil
}

// pathMark brackets PATH in shellPath's output, apart from anything the
// user's profile prints.
const pathMark = "\x1frepogo-path\x1f"

// shellPath is PATH as the user's login shell sets it.
func shellPath(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/zsh"
	}
	out, err := exec.CommandContext(ctx, shell, "-l", "-c", `printf '\037repogo-path\037%s\037repogo-path\037' "$PATH"`).Output()
	if err != nil {
		return "", err
	}
	_, after, ok := strings.Cut(string(out), pathMark)
	path, _, closed := strings.Cut(after, pathMark)
	if !ok || !closed {
		return "", errors.New("the login shell printed no PATH")
	}
	return path, nil
}
