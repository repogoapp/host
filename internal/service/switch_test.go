package service

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/repogoapp/host/internal/apphome"
)

func TestSwitchExclusive(t *testing.T) {
	dir := t.TempDir()
	lock, err := LockChanges(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if f, err := LockChanges(dir); err == nil {
		f.Close()
		t.Fatal("two installers admitted")
	}
}

func TestSwitchRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "switch.json")
	sw := Switch{ID: "example", Plist: []byte("original")}
	fail := errors.New("did not start")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var restored bool
	err := sw.Transfer(ctx, path, false, func(ctx context.Context, undo bool) error {
		var saved Switch
		if found, err := apphome.ReadJSON(path, &saved); err != nil || !found || string(saved.Plist) != "original" {
			t.Fatal("missing rollback data")
		}
		if !undo {
			cancel()
			return fail
		}
		restored = true
		return ctx.Err()
	})
	if !restored || !errors.Is(err, fail) {
		t.Fatalf("rollback: %v, %v", restored, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("still pending")
	}
	if err := sw.Transfer(t.Context(), path, false, func(context.Context, bool) error { return fail }); err == nil {
		t.Fatal("hid rollback failure")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("lost recovery data")
	}
	if err := sw.Transfer(t.Context(), path, true, func(_ context.Context, undo bool) error {
		if !undo {
			t.Fatal("retried broken target")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("still pending")
	}
}
