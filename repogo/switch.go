package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/hostinfo"
	"github.com/repogoapp/host/internal/release"
	"github.com/repogoapp/host/internal/service"
)

const switchFile = "host-switch.json"

// The bundled command runs detached from the window. Only the app can
// register or unregister its own login item.
func switchCommand(ctx context.Context, _ *flag.FlagSet, args []string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	app := release.DesktopApp(exe)
	if runtime.GOOS != "darwin" || app == "" || len(args) != 1 || args[0] == "" {
		return errors.New("open RepoGo to change the environment")
	}
	dir, err := apphome.Dir()
	if err != nil {
		return err
	}
	lock, err := service.LockChanges(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	return transfer(ctx, dir, app, args[0])
}

func transfer(ctx context.Context, dir, app, request string) error {
	s, err := service.New()
	if err != nil {
		return err
	}
	cli := s.CommandLine()
	path := filepath.Join(dir, switchFile)
	var sw service.Switch
	pending, err := apphome.ReadJSON(path, &sw)
	if err != nil {
		return err
	}
	recovering := request == "recover"
	if recovering && !pending {
		return nil
	}
	if pending && (!recovering || app != sw.App) {
		return errors.New("reopen RepoGo to finish the previous switch")
	}
	link := filepath.Join(dir, "bin", "repogo")
	binary, err := filepath.EvalSymlinks(link)
	if err != nil && !pending {
		return errors.New("reinstall the command line environment first")
	}
	if !pending {
		var current hostinfo.Status
		if err := call(ctx, "host.status", nil, &current); err != nil {
			return err
		}
		sw = service.Switch{App: app, ID: current.HostID, From: current.HostVersion, To: release.HostVersion()}
		if sw.ID == "" || current.UpdateWaiting != nil || !release.Compatible(sw.To, sw.From) {
			return errors.New("update the destination first and wait for the environment to restart")
		}
		if _, err := os.Stat(filepath.Join(dir, "update.json")); !os.IsNotExist(err) {
			return errors.New("wait for the environment update to finish")
		}
		if request == "cli" {
			if current.Install != "app" || release.Install() != "cli" || !sameExecutable(binary) || binaryVersion(ctx, filepath.Join(app, "Contents/Resources/bin/repogo")) != sw.From {
				return errors.New("check the installed environment versions and try again")
			}
			if installed, err := cli.Installed(); err != nil || installed {
				return errors.New("a command line service already exists")
			}
		} else {
			if current.Install != "cli" || current.HostID != request || current.Version != sw.From || binaryVersion(ctx, binary) != sw.From {
				return errors.New("the command line environment changed. Check its version and try again")
			}
			sw.Plist, err = cli.Snapshot(ctx, link, binary)
			if err != nil {
				return err
			}
		}
	}
	// A crash after the new job answered needs only the final commit.
	if recovering {
		var current hostinfo.Status
		target := "cli"
		if len(sw.Plist) > 0 {
			target = "app"
		}
		if call(ctx, "host.status", nil, &current) == nil && matchesInstallation(current, sw.ID, target, sw.To) {
			return os.Remove(path)
		}
	}
	return sw.Transfer(ctx, path, recovering, func(ctx context.Context, undo bool) error {
		version := sw.To
		if undo {
			version = sw.From
		}
		fromCLI := len(sw.Plist) > 0
		if fromCLI != undo {
			if err := cli.Uninstall(ctx); err != nil {
				return err
			}
			if err := loginItem(ctx, sw.App, "start"); err != nil {
				return err
			}
			return waitInstallation(ctx, sw.ID, "app", version)
		}
		if installed, err := cli.Installed(); err != nil {
			return err
		} else if !installed {
			if err := loginItem(ctx, sw.App, "stop"); err != nil {
				return err
			}
			if err := cli.WaitUnloaded(ctx); err != nil {
				return err
			}
		}
		if undo {
			if err := cli.Restore(ctx, sw.Plist); err != nil {
				return err
			}
		} else {
			if err := cli.Install(ctx, binary); err != nil {
				return err
			}
			if err := cli.Start(ctx); err != nil {
				return err
			}
		}
		return waitInstallation(ctx, sw.ID, "cli", version)
	})
}

func sameExecutable(binary string) bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	resolved, err := filepath.EvalSymlinks(exe)
	return err == nil && resolved == binary
}

func binaryVersion(ctx context.Context, bin string) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "version", "--host").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func loginItem(ctx context.Context, app, action string) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(app, "Contents/MacOS/RepoGo"), "--repogo-login-"+action)
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("couldn't %s RepoGo in Login Items. Check System Settings", action)
	}
	return nil
}

func matchesInstallation(status hostinfo.Status, id, install, version string) bool {
	return id != "" && status.HostID == id && status.Install == install && status.HostVersion == version
}

func waitInstallation(ctx context.Context, id, install, version string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	for {
		var status hostinfo.Status
		if call(ctx, "host.status", nil, &status) == nil && matchesInstallation(status, id, install, version) {
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("the expected environment didn't start in time")
		case <-time.After(250 * time.Millisecond):
		}
	}
}
