package assistants

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/permissions"
)

// asking is a fake that lacks control of one app.
type asking struct {
	fake
	missing bool
}

func (a *asking) needsAccess() bool  { return a.missing }
func (a *asking) controls() []string { return []string{"com.example.app"} }

// askLog is a fake Permissions recording each ask.
type askLog struct{ asked []permissions.ID }

func (l *askLog) AskOnce(_ context.Context, id permissions.ID) { l.asked = append(l.asked, id) }

func TestAccessIsAskedAsADeviceOpensTheScreenNeverInTheBackground(t *testing.T) {
	a, asks := &asking{missing: true}, &askLog{}
	s := accessService(a, asks)

	s.List(t.Context())
	s.publish(t.Context())
	s.DeviceShows("phone", false)
	if len(asks.asked) != 0 {
		t.Fatalf("asked from a background read or a device leaving: %v", asks.asked)
	}
	s.DeviceShows("phone", true)
	if len(asks.asked) != 1 || asks.asked[0] != permissions.IDAppControl {
		t.Fatalf("asked %v", asks.asked)
	}
	a.missing = false
	s.DeviceShows("ipad", true)
	if len(asks.asked) != 1 {
		t.Fatal("asked with nothing missing")
	}
}

func TestControlTargetsAreTheAssistantsApps(t *testing.T) {
	s := accessService(&asking{}, &askLog{})
	if got := s.ControlTargets(); len(got) != 1 || got[0] != "com.example.app" {
		t.Fatalf("targets %v", got)
	}
}

func accessService(d driver, p Permissions) *Service {
	return &Service{drivers: []driver{d}, events: &sink{}, log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		changing: make(chan struct{}, 1), owned: ownership{by: map[string]owner{}, pending: map[string]*time.Timer{}},
		Permissions: p}
}
