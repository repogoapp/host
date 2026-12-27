package hostinfo

import (
	"encoding/json"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/power"
	"github.com/repogoapp/host/internal/release"
)

type reading struct {
	b  power.Battery
	ok bool
}

func (r reading) Battery() (power.Battery, bool) { return r.b, r.ok }

func TestStatusCarriesTheBatteryOnceRead(t *testing.T) {
	status := newService(reading{}).Status()
	if status.Battery != nil {
		t.Fatalf("battery %+v before the first reading", status.Battery)
	}
	raw, _ := json.Marshal(status)
	if strings.Contains(string(raw), `"battery"`) {
		t.Fatalf("status %s names a battery it has not read", raw)
	}

	want := power.Battery{Present: true, Percent: 42, Charging: true, PluggedIn: true}
	if status = newService(reading{want, true}).Status(); status.Battery == nil || *status.Battery != want {
		t.Fatalf("battery %+v, want %+v", status.Battery, want)
	}
}

func TestStatusNamesTheHost(t *testing.T) {
	saved := ""
	s := New(Deps{HostID: "h1", DefaultName: "Servers-Mac-Studio", SavedName: func() string { return saved },
		Power: reading{}, Relay: func() bool { return false }, ReadDevice: func() Device { return studio }})
	raw, _ := json.Marshal(s.Status())
	if !strings.Contains(string(raw), `"host_id":"h1","name":"Servers-Mac-Studio","default_name":"Servers-Mac-Studio"`) {
		t.Fatalf("status %s, want the machine's own name with none saved", raw)
	}
	saved = "Build Box"
	if got := s.Status(); got.Name != "Build Box" || got.DefaultName != "Servers-Mac-Studio" || s.Name() != "Build Box" {
		t.Fatalf("status %+v, want the saved name over the default", got)
	}
}

// noName is a host no device has named.
func noName() string { return "" }

func newService(p Battery) *Service {
	return New(Deps{SavedName: noName, Power: p, Relay: func() bool { return false }, ReadDevice: func() Device { return studio }})
}

var studio = Device{OS: "macos", OSVersion: "26.1", FormFactor: FormDesktop, ModelName: "Mac Studio"}

func TestADevelopmentBuildCannotUpdate(t *testing.T) {
	got := newService(reading{}).Release(t.Context())
	if got.Version != "dev" || got.CanUpdate || got.Status != "unknown" {
		t.Fatalf("Release = %+v, want dev, no update, unknown", got)
	}
}

func TestReleaseSaysWhetherTheHostIsBehind(t *testing.T) {
	version, repository := release.Version, release.Repository
	release.Version, release.Repository = "1.2.0", "repogo/host"
	defer func() { release.Version, release.Repository = version, repository }()

	for _, tc := range []struct{ latest, want string }{
		{"", "unknown"}, {"1.2.0", "current"}, {"1.3.0", "behind"},
	} {
		s := newService(reading{})
		// Checked just now, so the test asks GitHub nothing.
		s.checked, s.latest = time.Now(), tc.latest
		if got := s.Release(t.Context()); got.Status != tc.want || !got.CanUpdate {
			t.Errorf("latest %q: %+v, want %s", tc.latest, got, tc.want)
		}
	}
}

func TestStatusCarriesTheHomeVolume(t *testing.T) {
	status := newService(reading{}).Status()
	if s := status.Storage; s == nil || s.TotalBytes == 0 || s.FreeBytes > s.TotalBytes {
		t.Fatalf("storage %+v, want the home volume with free within total", s)
	}
}

func TestTailnetPortOnlyForTheServedAddress(t *testing.T) {
	s := New(Deps{SavedName: noName, Power: reading{}, Relay: func() bool { return false }, ReadDevice: func() Device { return Device{} }})
	s.SetTailnet("100.81.230.35", 47443)
	if got := s.network(Network{Tailscale: &Tailscale{IP: "100.81.230.35"}}).Tailscale.Port; got != 47443 {
		t.Fatalf("served address: port %d, want 47443", got)
	}
	// Tailscale moved the machine to a new address the host hasn't bound yet.
	if got := s.network(Network{Tailscale: &Tailscale{IP: "100.64.0.9"}}).Tailscale.Port; got != 0 {
		t.Fatalf("unserved address: port %d, want none", got)
	}
}

// --lan serves only a private address on a real interface: never the
// internet, a work VPN, or the tailnet.
func TestTheLocalNetworkIsPrivateAndNotATunnel(t *testing.T) {
	wifi := &net.Interface{Name: "en0", Flags: net.FlagUp | net.FlagBroadcast}
	for _, c := range []struct {
		ip    string
		iface *net.Interface
		want  bool
	}{
		{"192.168.1.102", wifi, true},
		{"10.0.4.12", wifi, true},
		{"172.20.10.3", wifi, true}, // an iPhone hotspot
		{"64.135.138.236", wifi, false},
		{"100.81.230.35", wifi, false},
		{"10.8.0.2", &net.Interface{Name: "utun4", Flags: net.FlagUp | net.FlagPointToPoint}, false},
		{"10.8.0.2", &net.Interface{Name: "wg0", Flags: net.FlagUp}, false},
		{"192.168.1.102", nil, false},
	} {
		if got := isLocalNetwork(netip.MustParseAddr(c.ip), c.iface); got != c.want {
			t.Errorf("%s on %v: %t, want %t", c.ip, c.iface, got, c.want)
		}
	}
}

func TestScreensCapabilityFollowsWhatTheMachineCanShow(t *testing.T) {
	has := func(caps []string, want string) bool {
		for _, c := range caps {
			if c == want {
				return true
			}
		}
		return false
	}
	s := New(Deps{SavedName: noName, Power: reading{}, Relay: func() bool { return false }, ReadDevice: func() Device { return studio },
		Screens: func() bool { return true }})
	if caps := s.Status().Capabilities; !has(caps, CapabilityScreens) || !has(caps, CapabilityScreensChanged) {
		t.Fatalf("capabilities %v, want screens", caps)
	}
	if caps := newService(reading{}).Status().Capabilities; has(caps, CapabilityScreens) {
		t.Fatalf("capabilities %v without screens", caps)
	}
}

func TestStatusSeparatesAppAndEnvironmentVersions(t *testing.T) {
	version, bundled := release.Version, release.BundledVersion
	t.Cleanup(func() { release.Version, release.BundledVersion = version, bundled })
	release.Version, release.BundledVersion = "1.2.3", "0.1.59"
	status := newService(reading{}).Status()
	if status.Version != "1.2.3" || status.HostVersion != "0.1.59" {
		t.Fatalf("version %q, host version %q", status.Version, status.HostVersion)
	}
}

func TestSwiftPreviewCapability(t *testing.T) {
	for _, supported := range []bool{true, false} {
		s := New(Deps{SavedName: noName, Power: reading{}, Relay: func() bool { return false }, ReadDevice: func() Device { return studio }, SwiftPreview: func() bool { return supported }})
		if slices.Contains(s.Status().Capabilities, CapabilitySwiftPreview) != supported {
			t.Fatalf("support = %v", supported)
		}
	}
}

func TestCapabilitiesAtStartup(t *testing.T) {
	started := make(chan struct{}, 2)
	releaseProbe := make(chan struct{})
	probe := func() bool {
		started <- struct{}{}
		<-releaseProbe
		return true
	}
	s := New(Deps{SavedName: noName, Power: reading{}, Relay: func() bool { return false },
		ReadDevice: func() Device { return studio }, SwiftPreview: probe, Screens: probe})

	// Both probes must start before either can finish.
	for range 2 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			close(releaseProbe)
			t.Fatal("capability probes did not start together")
		}
	}
	early := s.ReadyCapabilities()
	close(releaseProbe)
	if early != nil {
		t.Fatalf("partial capabilities in hello: %v", early)
	}
	status := s.Status().Capabilities
	if !slices.Contains(status, CapabilitySwiftPreview) || !slices.Contains(status, CapabilityScreens) {
		t.Fatalf("missing capabilities: %v", status)
	}
	if !slices.Equal(status, s.ReadyCapabilities()) {
		t.Fatal("hello and status disagree")
	}
	status[0] = "changed"
	if s.Status().Capabilities[0] == "changed" {
		t.Fatal("caller mutated the shared capabilities")
	}
	if len(started) != 0 {
		t.Fatal("capabilities probed again")
	}
}
