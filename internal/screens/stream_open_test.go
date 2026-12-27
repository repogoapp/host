//go:build darwin

package screens

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/emit"
)

// viewEvents hands on each view the screens send.
type viewEvents struct {
	fakeEvents
	views chan ViewChanged
}

func (e *viewEvents) Publish(_ emit.Room, ev emit.Stateful, _ func(emit.Event, bool) emit.Verdict) bool {
	if v, ok := ev.(ViewChanged); ok {
		e.views <- v
	}
	return true
}

// A stream opens without waiting for the simulator's settings, which still
// arrive after it, even when the view closed first.
func TestAStreamOpensBeforeItsSettingsAreRead(t *testing.T) {
	dir := t.TempDir()
	release := filepath.Join(dir, "release")
	script := `#!/bin/sh
case "$2" in
list) echo '{"devices":{"com.apple.CoreSimulator.SimRuntime.iOS-27-2":[{"udid":"A","name":"iPhone","state":"Booted"}]}}' ;;
ui) while [ ! -e "` + release + `" ]; do sleep 0.02; done; [ "$4" = appearance ] && echo dark ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "xcrun"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	// Another home, so the list isn't this machine's own, kept by an earlier test.
	t.Setenv("HOME", dir)
	if ios, _ := available(t.Context()); !ios {
		t.Skip("no simulators on this machine")
	}

	events := &viewEvents{views: make(chan ViewChanged, 8)}
	m := NewManager(events, slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	input := make(chan StreamInput)
	defer close(input)
	// Refusing the ready message ends the stream before it starts a capture.
	opened := errors.New("opened")
	ended := make(chan error, 1)
	go func() {
		ended <- m.Stream(ctx, StreamRequest{Versions: []int{1}, Codecs: []Codec{"h264"}, Screen: "A"}, Phone{},
			func([]byte) error { return nil }, func(any) error { return opened }, input)
	}()
	select {
	case err := <-ended:
		if !errors.Is(err, opened) {
			t.Fatalf("stream ended with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream waited for the settings")
	}

	cancel()
	if err := os.WriteFile(release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	select {
	case v := <-events.views:
		if v.State == nil || v.State.Appearance == nil || *v.State.Appearance != AppearanceDark {
			t.Fatalf("view %+v, want the settings read", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the settings never arrived")
	}
}
