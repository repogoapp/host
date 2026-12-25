package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func watchedApp(t *testing.T, gone time.Duration) (exe string, replaced chan string, deleted, missing chan struct{}) {
	t.Helper()
	was, heard := appDeletedAfter, appLooked
	started := make(chan struct{})
	missing = make(chan struct{}, 1)
	appDeletedAfter = gone
	appLooked = func(found bool) {
		if found {
			close(started)
			return
		}
		select {
		case missing <- struct{}{}:
		default:
		}
	}
	exe = filepath.Join(t.TempDir(), "repogo")
	writeHost(t, exe, "1")
	replaced, deleted = make(chan string, 1), make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		watchApp(ctx, slog.New(slog.DiscardHandler), exe,
			func(_ context.Context, to string) { replaced <- to }, func() { deleted <- struct{}{} })
	}()
	t.Cleanup(func() { cancel(); <-done; appDeletedAfter, appLooked = was, heard })
	<-started // it reads the binary it started from first
	return exe, replaced, deleted, missing
}

func writeHost(t *testing.T, exe, version string) {
	t.Helper()
	if err := os.WriteFile(exe, []byte("#!/bin/sh\necho "+version+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestADeletedAppStopsItsHost(t *testing.T) {
	exe, replaced, deleted, _ := watchedApp(t, 0)
	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	select {
	case <-deleted:
	case to := <-replaced:
		t.Fatalf("read as an update to %q", to)
	case <-time.After(5 * time.Second):
		t.Fatal("still serving")
	}
}

// An update leaves the binary missing for a moment.
func TestAnUpdateIsNotADeletion(t *testing.T) {
	exe, replaced, deleted, missing := watchedApp(t, time.Minute)
	if err := os.Remove(exe); err != nil {
		t.Fatal(err)
	}
	select {
	case <-missing:
	case <-time.After(5 * time.Second):
		t.Fatal("never looked while it was gone")
	}
	writeHost(t, exe, "2")
	select {
	case to := <-replaced:
		if to != "2" {
			t.Fatalf("replaced by %q", to)
		}
	case <-deleted:
		t.Fatal("read as a deletion")
	case <-time.After(5 * time.Second):
		t.Fatal("missed the update")
	}
}
