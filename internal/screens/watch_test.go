package screens

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/testwait"
)

const testUDID = "929382D1-ADB6-492E-BD75-B9149399062F"

// Only the files that hold a device's state count: a running simulator writes
// hundreds of others a minute.
func TestOnlyStateFilesMove(t *testing.T) {
	p := places{simulators: "/sims", avds: "/avd", running: []string{"/run"}, sharing: "/launchd/disabled.plist"}
	for path, want := range map[string]move{
		"/sims/" + testUDID + "/device.plist":           moveList,
		"/sims/" + testUDID:                             moveList,
		"/sims/device_set.plist":                        moveList,
		"/sims/" + testUDID + "/data/tmp/device.plist":  moveNone,
		"/sims/" + testUDID + "/data/Library/a.sqlite":  moveNone,
		"/avd/Pixel_11.ini":                             moveList,
		"/avd/Pixel_11.avd":                             moveList,
		"/avd/Pixel_11.avd/hardware-qemu.ini":           moveNone,
		"/run/pid_123.ini":                              moveEmulator,
		"/run/123/token.jwk":                            moveNone,
		"/launchd/disabled.plist":                       moveSharing,
		"/launchd/com.apple.xpc.launchd.disabled.plist": moveNone,
	} {
		if got := p.moved(path); got != want {
			t.Errorf("moved(%s) = %d, want %d", path, got, want)
		}
	}
	// Off a Mac there are no simulators and no setting.
	if got := (places{avds: "/avd"}).moved("/device_set.plist"); got != moveNone {
		t.Errorf("no simulators: moved = %d", got)
	}
}

type changes struct {
	fakeEvents
	sent chan emit.Event
}

func (c *changes) All(ev emit.Event) { c.sent <- ev }

// watched runs Watch over an empty home until the test ends; a wake left by
// another test's boot is dropped.
func watched(t *testing.T) (events *changes, avds string) {
	t.Helper()
	home := t.TempDir()
	avds = filepath.Join(home, "avds")
	if err := os.Mkdir(avds, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("ANDROID_AVD_HOME", avds)
	select {
	case <-transitions.moved:
	default:
	}
	events = &changes{sent: make(chan emit.Event, 64)}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		NewManager(events, slog.New(slog.DiscardHandler)).Watch(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })
	return events, avds
}

// Files that keep changing still reach devices: the event waits for quiet,
// but not forever.
func TestWatchHearsAnEmulatorAdded(t *testing.T) {
	events, avds := watched(t)
	testwait.For(t, "the new emulator's event", func() bool {
		if err := os.WriteFile(filepath.Join(avds, "Pixel.ini"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return len(events.sent) > 0
	})
}

// A boot from here writes no file a watcher could see finish, so it says so
// itself; its several steps are one event.
func TestWatchSendsOneEventPerBoot(t *testing.T) {
	events, _ := watched(t)
	for want := 1; want <= 2; want++ {
		for range 5 {
			transitions.set("Pixel", StateBooting)
		}
		transitions.set("Pixel", "")
		testwait.For(t, "the boot's event", func() bool { return len(events.sent) >= want })
		if got := len(events.sent); got != want {
			t.Fatalf("%d boots sent %d events", want, got)
		}
	}
	if ev := <-events.sent; ev.Method() != "screens.changed" {
		t.Fatalf("sent %s", ev.Method())
	}
}
