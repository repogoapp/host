package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/release"
	"github.com/repogoapp/host/internal/remotehost"
	"github.com/repogoapp/host/internal/service"
)

// desktopOwner follows the last serving binary even while its login item is off.
// An app removed from disk leaves the command free to install again.
func desktopOwner(dir string) (string, error) {
	data, err := os.ReadFile(filepath.Join(dir, remotehost.HostBinFile))
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	bin := strings.TrimSpace(string(data))
	app := release.DesktopApp(bin)
	if app == "" {
		return "", nil
	}
	if _, err = os.Stat(bin); os.IsNotExist(err) {
		return "", nil
	}
	return app, err
}

// A live app and one stopped from its menu both own the registration.
// The installer, unlike an ordinary invocation, can ask to take it back.
func changeService(ctx context.Context, install bool, change func() error) error {
	if runtime.GOOS != "darwin" {
		return change()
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
	if _, err := os.Stat(filepath.Join(dir, switchFile)); !os.IsNotExist(err) {
		return errors.New("reopen RepoGo to finish switching environments")
	}
	app, err := desktopOwner(dir)
	if err != nil {
		return err
	}
	if app == "" {
		return change()
	}
	if !install {
		return service.ErrDesktopApp
	}
	if !stdin.terminal() {
		return errors.New("RepoGo runs this environment. Run repogo install in a terminal to switch")
	}
	if err := confirm("RepoGo runs this environment. Switch to the command line? This stops running chats, terminals, actions, voice sessions and recordings.", false); err != nil {
		return err
	}
	if err := transfer(ctx, dir, app, "cli"); err != nil {
		return err
	}
	linkOnPath(os.Stdout)
	return nil
}
