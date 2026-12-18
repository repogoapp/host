package screens

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/jpeg"
	"log/slog"
	"runtime"
	"testing"

	"github.com/repogoapp/host/internal/screens/capture"
)

// macDisplay is the Mac's display controller, registered with m.
func macDisplay(m *Manager) *controller {
	c := newController(Screen{ID: DisplayID, Kind: KindDisplay, Platform: PlatformMacOS}, m)
	m.controllers[DisplayID] = c
	return c
}

func TestMacScreenshotWithNoLiveViewSaysOpenRemoteDesktop(t *testing.T) {
	m := NewManager(&fakeEvents{}, slog.New(slog.DiscardHandler))
	_, err := m.Screenshot(context.Background(), DisplayID, 480)
	want := errNoDisplaySession
	if runtime.GOOS != "darwin" {
		want = ErrUnsupported
	}
	if !errors.Is(err, want) {
		t.Fatalf("no controller: %v, want %v", err, want)
	}
	macDisplay(m)
	if _, err := m.Screenshot(context.Background(), DisplayID, 480); !errors.Is(err, want) {
		t.Fatalf("no live view: %v, want %v", err, want)
	}
	var e *Error
	if errors.As(errNoDisplaySession, &e); e == nil || e.Code != ErrorUnsupported {
		t.Fatalf("code %+v, want unsupported, which shipped phones read", e)
	}
}

func TestMacScreenshotComesFromTheLiveViewsFramebuffer(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("a Mac's display")
	}
	m := NewManager(&fakeEvents{}, slog.New(slog.DiscardHandler))
	c := macDisplay(m)
	// A fake screencap child: the screenshot action answered from a
	// 1920x1080 framebuffer, as the child encodes its VNC screen.
	pixels := make([]byte, 1920*1080*4)
	var asked capture.Input
	c.views = append(c.views, &liveView{forward: func(in capture.Input) error {
		asked = in
		go func() {
			shot, err := capture.StillJPEG(pixels, 1920, 1080, 480)
			if err != nil {
				t.Error(err)
				return
			}
			data, _ := json.Marshal(shot)
			done, _ := json.Marshal(map[string]any{"done": map[string]any{"id": in.ID, "data": json.RawMessage(data)}})
			c.fromSimcap(done)
		}()
		return nil
	}})
	shot, err := m.Screenshot(context.Background(), DisplayID, 480)
	if err != nil {
		t.Fatal(err)
	}
	if asked.Action != capture.ActionScreenshot || asked.Value != "480" {
		t.Fatalf("asked %+v", asked)
	}
	img, err := jpeg.Decode(bytes.NewReader(shot))
	if err != nil {
		t.Fatal(err)
	}
	if size := img.Bounds().Size(); size.X != 480 || size.Y != 270 {
		t.Fatalf("size %v, want 480x270", size)
	}
}
