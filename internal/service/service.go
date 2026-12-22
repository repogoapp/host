// Package service manages the user's background host.
package service

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/release"
	"github.com/repogoapp/host/internal/syscmd"
)

const label = "app.repogo.host"

type Service struct {
	path string
	log  string
	home string
	// app is the desktop app this binary runs inside, which registers the
	// host as its own login item: the CLI never installs a service for it.
	app string
}

// ErrDesktopApp is what the CLI's service commands answer inside the
// desktop app, which starts, stops and removes its own login item.
var ErrDesktopApp = errors.New("RepoGo runs this environment as a login item. Open RepoGo to start it, or switch it off in System Settings › General › Login Items")

func New() (*Service, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	s := &Service{home: home}
	switch runtime.GOOS {
	case "darwin":
		s.path = filepath.Join(home, "Library/LaunchAgents", label+".plist")
		s.log = filepath.Join(home, "Library/Logs/repogo/host.log")
		if exe, err := os.Executable(); err == nil {
			s.app = release.DesktopApp(exe)
		}
	case "linux":
		config, err := os.UserConfigDir()
		if err != nil {
			return nil, err
		}
		s.path = filepath.Join(config, "systemd/user", label+".service")
		if s.log, err = apphome.Path("host.log"); err != nil {
			return nil, err
		}
	case "windows":
		if s.path, err = apphome.Path("host-task.cmd"); err != nil {
			return nil, err
		}
		if s.log, err = apphome.Path("host.log"); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("repogo supports macOS, Linux and Windows")
	}
	return s, nil
}

// Supervised reports whether this process is the service, which launchd's
// KeepAlive or systemd's Restart=always starts again whenever it exits.
func Supervised() bool {
	switch runtime.GOOS {
	case "darwin":
		return os.Getenv("XPC_SERVICE_NAME") == label
	case "linux":
		cgroup, err := os.ReadFile("/proc/self/cgroup")
		return err == nil && strings.Contains(string(cgroup), "/"+label+".service")
	case "windows":
		// The task's launcher sets it, and starts the host again when it exits.
		return os.Getenv("REPOGO_SERVICE") == label
	}
	return false
}

func (s *Service) Installed() (bool, error) {
	if s.app != "" {
		return true, nil
	}
	_, err := os.Stat(s.path)
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

// Runs reports whether the installed unit starts binary. A unit left by another
// copy of repogo, moved or deleted since, would never start and needs reinstalling.
func (s *Service) Runs(binary string) (bool, error) {
	if s.app != "" {
		return true, nil
	}
	body, err := os.ReadFile(s.path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return strings.Contains(string(body), program(runtime.GOOS, binary)), nil
}

// Linger lets the systemd user manager, and so the host, start at boot rather
// than at the user's first login. logind allows it for oneself through polkit
// on most distributions; elsewhere it needs root, and the error says how.
func Linger(ctx context.Context) error {
	if runtime.GOOS != "linux" {
		return nil
	}
	u, err := user.Current()
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join("/var/lib/systemd/linger", u.Username)); err == nil {
		return nil
	}
	if err := command(ctx, "loginctl", "enable-linger", u.Username); err != nil {
		return fmt.Errorf("the host starts when %s logs in; to start it at boot, run: sudo loginctl enable-linger %s", u.Username, u.Username)
	}
	return nil
}

func (s *Service) Install(ctx context.Context, binary string) error {
	if s.app != "" {
		return nil
	}
	if runtime.GOOS == "windows" {
		if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
			return err
		}
		return s.installTask(ctx, binary)
	}
	// The invoking shell's PATH includes the user's Node and agent installations.
	body := s.unit(runtime.GOOS, binary, os.Getenv("PATH"))
	for _, dir := range []string{filepath.Dir(s.path), filepath.Dir(s.log)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	if err := os.WriteFile(s.path, []byte(body), 0o600); err != nil {
		return err
	}
	if runtime.GOOS == "linux" {
		return command(ctx, "systemctl", "--user", "daemon-reload")
	}
	return nil
}

// unit is the launchd plist (darwin) or systemd unit that runs binary with path.
func (s *Service) unit(goos, binary, path string) string {
	if goos == "darwin" {
		return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict>
<key>Label</key><string>%s</string>
<key>ProgramArguments</key><array>%s</array>
<key>EnvironmentVariables</key><dict><key>PATH</key><string>%s</string></dict>
<key>WorkingDirectory</key><string>%s</string>
<key>RunAtLoad</key><true/><key>KeepAlive</key><true/>
<key>ThrottleInterval</key><integer>5</integer>
<key>ExitTimeOut</key><integer>30</integer>
<key>ProcessType</key><string>Interactive</string>
<key>StandardOutPath</key><string>%s</string>
<key>StandardErrorPath</key><string>%s</string>
</dict></plist>
`, label, program(goos, binary), xmlEscape(path), xmlEscape(s.home), xmlEscape(s.log), xmlEscape(s.log))
	}
	return fmt.Sprintf(`[Unit]
Description=RepoGo host
[Service]
%s
WorkingDirectory=%s
Environment=%s
Restart=always
RestartSec=5
TimeoutStopSec=30
StandardOutput=append:%s
StandardError=append:%s
[Install]
WantedBy=default.target
`, program(goos, binary), strings.ReplaceAll(s.home, "%", "%%"), systemdQuote("PATH="+path), strings.ReplaceAll(s.log, "%", "%%"), strings.ReplaceAll(s.log, "%", "%%"))
}

// program is the line of the unit that starts binary, as it is written there.
func program(goos, binary string) string {
	switch goos {
	case "windows":
		return `"` + cmdEscape(binary) + `" serve`
	case "darwin":
		return "<string>" + xmlEscape(binary) + "</string><string>serve</string>"
	}
	return "ExecStart=" + systemdQuote(strings.ReplaceAll(binary, "$", "$$")) + " serve"
}

func xmlEscape(v string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(v))
	return b.String()
}

// systemdQuote quotes v so systemd's percent specifiers stay literal.
func systemdQuote(v string) string { return strconv.Quote(strings.ReplaceAll(v, "%", "%%")) }

func (s *Service) loaded(ctx context.Context) bool {
	switch runtime.GOOS {
	case "windows":
		return taskRunning(ctx)
	case "darwin":
		return command(ctx, "launchctl", "print", s.target()) == nil
	}
	return command(ctx, "systemctl", "--user", "is-active", "--quiet", label) == nil
}

func (s *Service) target() string { return fmt.Sprintf("gui/%d/%s", os.Getuid(), label) }

func (s *Service) Start(ctx context.Context) error {
	if runtime.GOOS == "windows" {
		return startTask(ctx)
	}
	if runtime.GOOS == "darwin" {
		if !s.loaded(ctx) {
			if s.app != "" {
				return ErrDesktopApp
			}
			if err := command(ctx, "launchctl", "enable", s.target()); err != nil {
				return err
			}
			if err := command(ctx, "launchctl", "bootstrap", fmt.Sprintf("gui/%d", os.Getuid()), s.path); err != nil {
				return err
			}
		}
		// launchd can hold a bootstrapped RunAtLoad job as a pending speculative
		// spawn; kickstart runs it now and leaves a running host alone.
		return command(ctx, "launchctl", "kickstart", s.target())
	}
	if s.loaded(ctx) {
		return nil
	}
	return command(ctx, "systemctl", "--user", "enable", "--now", label)
}

func (s *Service) Stop(ctx context.Context) error {
	if runtime.GOOS == "windows" {
		return s.stopTask(ctx)
	}
	if runtime.GOOS == "darwin" {
		if !s.loaded(ctx) {
			return nil
		}
		if err := command(ctx, "launchctl", "bootout", s.target()); err != nil {
			return err
		}
		return s.WaitUnloaded(ctx)
	}
	if !s.loaded(ctx) {
		return nil
	}
	return command(ctx, "systemctl", "--user", "stop", label)
}

// WaitUnloaded waits out bootout, which returns while the host is still exiting;
// a bootstrap in that window finds the label loaded and is skipped.
func (s *Service) WaitUnloaded(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
	defer cancel()
	for s.loaded(ctx) {
		select {
		case <-ctx.Done():
		case <-time.After(250 * time.Millisecond):
		}
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("host did not stop: %w", err)
	}
	return nil
}

func (s *Service) Restart(ctx context.Context) error {
	if runtime.GOOS == "windows" {
		if err := s.stopTask(ctx); err != nil {
			return err
		}
		return startTask(ctx)
	}
	if runtime.GOOS == "darwin" {
		if !s.loaded(ctx) {
			return s.Start(ctx)
		}
		return command(ctx, "launchctl", "kickstart", "-k", s.target())
	}
	return command(ctx, "systemctl", "--user", "restart", label)
}

func (s *Service) Uninstall(ctx context.Context) error {
	if s.app != "" {
		return ErrDesktopApp
	}
	installed, err := s.Installed()
	if err != nil || !installed {
		return err
	}
	if err := s.Stop(ctx); err != nil {
		return err
	}
	switch runtime.GOOS {
	case "linux":
		if err := command(ctx, "systemctl", "--user", "disable", label); err != nil {
			return err
		}
	case "windows":
		if err := uninstallTask(ctx); err != nil {
			return err
		}
	}
	if err := os.Remove(s.path); err != nil {
		return err
	}
	if runtime.GOOS == "linux" {
		return command(ctx, "systemctl", "--user", "daemon-reload")
	}
	return nil
}

func (s *Service) Logs() error {
	cmd := exec.Command("tail", "-n", "50", "-F", s.log)
	if runtime.GOOS == "windows" {
		cmd = exec.Command("powershell", "-NoProfile", "-Command", "Get-Content -Tail 50 -Wait -LiteralPath $args[0]", s.log)
	}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func command(ctx context.Context, name string, args ...string) error {
	_, err := outputOf(ctx, name, args...)
	return err
}

func outputOf(ctx context.Context, name string, args ...string) (string, error) {
	return syscmd.Output(ctx, 30*time.Second, name, args...)
}
