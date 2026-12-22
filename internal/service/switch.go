package service

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/filelock"
)

// LockChanges serializes installers and handovers across processes.
func LockChanges(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "service.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	held, err := filelock.TryLock(f)
	if err != nil {
		f.Close()
		if held {
			return nil, errors.New("another environment change is in progress")
		}
		return nil, err
	}
	return f, nil
}

// Switch records the known working job before either registration changes.
type Switch struct {
	App   string
	ID    string
	From  string
	To    string
	Plist []byte
}

func (s *Service) CommandLine() *Service {
	cli := *s
	cli.app = ""
	return &cli
}

// Snapshot requires the standard installation and its loaded launch agent.
// A foreground server or an unrelated job with the same label must stay put.
func (s *Service) Snapshot(ctx context.Context, link, binary string) ([]byte, error) {
	ok, err := s.Runs(link)
	if !ok && err == nil {
		ok, err = s.Runs(binary)
	}
	if err != nil {
		return nil, err
	}
	out, err := outputOf(ctx, "launchctl", "print", s.target())
	if !ok || err != nil || !strings.Contains(out, "path = "+s.path+"\n") {
		return nil, errors.New("the command line service is not running from its installed location")
	}
	return os.ReadFile(s.path)
}

func (s *Service) Restore(ctx context.Context, plist []byte) error {
	if err := apphome.WriteFile(s.path, plist, 0600); err != nil {
		return err
	}
	return s.Start(ctx)
}

// Transfer commits only after the new environment answers. Recovery retries
// the source with a fresh context even if the caller was cancelled.
func (sw Switch) Transfer(ctx context.Context, path string, recoverOnly bool, move func(context.Context, bool) error) error {
	var cause error
	if !recoverOnly {
		if err := apphome.WriteJSON(path, sw, 0600); err != nil {
			return err
		}
		if cause = move(ctx, false); cause == nil {
			return os.Remove(path)
		}
	}
	if err := move(context.WithoutCancel(ctx), true); err != nil {
		return fmt.Errorf("couldn't restore the environment (%w). Reopen RepoGo to retry", err)
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	if cause != nil {
		return fmt.Errorf("%w. The previous environment is running again", cause)
	}
	return nil
}
