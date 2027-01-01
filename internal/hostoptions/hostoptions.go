// Package hostoptions is what the user switched on for this host: how phones
// reach it, what it sends out by itself, and what it serves at its public
// address. Each key is registered here with its default; only options in
// the store differ from it.
package hostoptions

import (
	"encoding/json"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/store"
)

func init() { emit.Register(Changed{}) }

// Options is every option's value, as host.setup and host.options_set answer.
// The pointers are always set; optional only because a host before them sends
// none, and a device then hides the switch.
type Options struct {
	// ExternalMCP serves RepoGo's MCP server, and plugins' own, to apps
	// outside RepoGo at the environment's public address (Connected Apps).
	ExternalMCP bool `json:"external_mcp"`
	// PublicPlugins serves the plugin methods that opted into the environment's
	// public address. Off, they still answer on this machine.
	PublicPlugins *bool `json:"public_plugins,omitempty"`
	// Relay links to RepoGo's relay, which phones away from this network come
	// through, and to its gateway, which public addresses do.
	Relay *bool `json:"relay,omitempty"`
	// Tailscale serves phones on this machine's Tailscale address.
	Tailscale *bool `json:"tailscale,omitempty"`
	// LAN serves phones on this machine's local network address.
	LAN *bool `json:"lan,omitempty"`
	// Notifications sends phones alerts and Live Activities.
	Notifications *bool `json:"notifications,omitempty"`
	// Updates looks for new versions, of this host and the CLIs it installs,
	// and for model prices.
	Updates *bool `json:"updates,omitempty"`
}

// Changed is host.options_changed: every device hears an option set.
type Changed Options

func (Changed) Method() string { return "host.options_changed" }

// The options' keys, in the store and on the wire.
const (
	KeyExternalMCP   = "external_mcp"
	KeyPublicPlugins = "public_plugins"
	KeyRelay         = "relay"
	KeyTailscale     = "tailscale"
	KeyLAN           = "lan"
	KeyNotifications = "notifications"
	KeyUpdates       = "updates"
)

// option is one key's default and who may set it.
type option struct {
	on bool
	// phone is set only by a paired device: programs on this machine can read
	// its local token, and none may publish it.
	phone bool
	// route is a way in. One always stays on, and a device can't turn off the
	// one it came in through: it would cut itself off.
	route bool
}

// registered is every option there is; any other key is refused. One that
// opens the host to people outside defaults off: the LAN's are strangers on a
// café's Wi-Fi, where the relay's and the tailnet's can't see the port.
var registered = map[string]option{
	KeyExternalMCP:   {on: false, phone: true},
	KeyPublicPlugins: {on: false, phone: true},
	KeyRelay:         {on: true, route: true},
	KeyTailscale:     {on: true, route: true},
	KeyLAN:           {on: false, route: true},
	KeyNotifications: {on: true},
	KeyUpdates:       {on: true},
}

// Store keeps the options: state.db's options.
type Store interface {
	Options() ([]store.Option, error)
	SetOption(o store.Option) error
}

// Service holds the options in memory, read on every public request.
type Service struct {
	store   Store
	changed func(Options)

	// setting holds one set from its save to its event, so two that cross
	// tell devices the value that was saved last.
	setting sync.Mutex

	mu  sync.Mutex
	cur map[string]bool
	// next closes at the next change.
	next chan struct{}
}

// New holds every option at its default until Load; changed hears each one
// set, after it's saved. defaults replaces the registered default of its keys.
func New(s Store, defaults map[string]bool, changed func(Options)) *Service {
	cur := map[string]bool{}
	for key, o := range registered {
		cur[key] = o.on
	}
	maps.Copy(cur, defaults)
	return &Service{store: s, changed: changed, cur: cur, next: make(chan struct{})}
}

// Load reads the saved options, once the store is open.
func (s *Service) Load() error {
	saved, err := s.store.Options()
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range saved {
		if _, ok := registered[o.Key]; !ok {
			continue // from a newer host, or one no longer registered
		}
		var on bool
		if json.Unmarshal(o.Value, &on) == nil {
			s.cur[o.Key] = on
		}
	}
	return nil
}

// Get is every option now.
func (s *Service) Get() Options {
	s.mu.Lock()
	defer s.mu.Unlock()
	at := func(key string) *bool { on := s.cur[key]; return &on }
	return Options{
		ExternalMCP: s.cur[KeyExternalMCP], PublicPlugins: at(KeyPublicPlugins), Relay: at(KeyRelay), Tailscale: at(KeyTailscale), LAN: at(KeyLAN),
		Notifications: at(KeyNotifications), Updates: at(KeyUpdates),
	}
}

// On reports whether the option is on now.
func (s *Service) On(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur[key]
}

// Next closes at the next change. Take it before reading an option, so a
// change between the two isn't missed.
func (s *Service) Next() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.next
}

// Setter is who sets an option.
type Setter struct {
	Device device.ID
	// Local is a caller on this machine rather than a paired device.
	Local bool
	// Route is the option a device came in through; empty for any other caller.
	Route string
}

// Set saves one option and tells every device.
func (s *Service) Set(key string, value json.RawMessage, by Setter) (Options, error) {
	o, ok := registered[key]
	if !ok {
		return Options{}, errkind.New(errkind.Invalid, fmt.Sprintf("%q isn't an option", key))
	}
	var on bool
	if err := json.Unmarshal(value, &on); err != nil {
		return Options{}, errkind.New(errkind.Invalid, key+" takes true or false")
	}
	if o.phone && by.Local {
		return Options{}, errkind.New(errkind.Denied, key+" is turned on from a paired device")
	}
	if o.route && !on && key == by.Route {
		return Options{}, errkind.New(errkind.Denied, "this device is connected through that; connect another way first")
	}
	s.setting.Lock()
	defer s.setting.Unlock()
	if o.route && !on && !s.otherRoute(key) {
		return Options{}, errkind.New(errkind.Invalid, "that would leave phones no way in; turn another on first")
	}
	if err := s.store.SetOption(store.Option{
		Key: key, Value: json.RawMessage(fmt.Sprint(on)), ChangedAt: time.Now().UnixMilli(), ChangedBy: string(by.Device),
	}); err != nil {
		return Options{}, err
	}
	s.mu.Lock()
	s.cur[key] = on
	close(s.next)
	s.next = make(chan struct{})
	s.mu.Unlock()
	out := s.Get()
	if s.changed != nil {
		s.changed(out)
	}
	return out, nil
}

// otherRoute reports whether a route besides key is on.
func (s *Service) otherRoute(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for other, o := range registered {
		if o.route && other != key && s.cur[other] {
			return true
		}
	}
	return false
}
