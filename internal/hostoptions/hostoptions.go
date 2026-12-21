// Package hostoptions is what the user switched on for this host from a paired
// phone, such as serving RepoGo's MCP server to outside apps. Each key is
// registered here with its default; anything that opens the environment to
// the internet defaults off.
package hostoptions

import (
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/store"
)

func init() { emit.Register(Changed{}) }

// Options is every option's value, as host.setup and host.options_set answer.
type Options struct {
	// ExternalMCP serves RepoGo's MCP server, and plugins' own, to apps
	// outside RepoGo at the environment's public address (Connected Apps).
	ExternalMCP bool `json:"external_mcp"`
}

// Changed is host.options_changed: every device hears an option set.
type Changed Options

func (Changed) Method() string { return "host.options_changed" }

// KeyExternalMCP is Options.ExternalMCP's key.
const KeyExternalMCP = "external_mcp"

// keys are the options a phone may set; any other key is refused. Every one
// is a bool that defaults off.
var keys = map[string]func(*Options) *bool{
	KeyExternalMCP: func(o *Options) *bool { return &o.ExternalMCP },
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

	mu  sync.Mutex
	cur Options
}

// New holds every option at its default until Load; changed hears each one
// set, after it's saved.
func New(s Store, changed func(Options)) *Service {
	return &Service{store: s, changed: changed}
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
		field, ok := keys[o.Key]
		if !ok {
			continue // from a newer host, or one no longer registered
		}
		var on bool
		if json.Unmarshal(o.Value, &on) == nil {
			*field(&s.cur) = on
		}
	}
	return nil
}

// Get is every option now.
func (s *Service) Get() Options {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur
}

// ExternalMCP reports whether outside apps may reach RepoGo's MCP server.
func (s *Service) ExternalMCP() bool { return s.Get().ExternalMCP }

// Set saves one option for by, the device that asked, and tells every device.
func (s *Service) Set(key string, value json.RawMessage, by device.ID) (Options, error) {
	field, ok := keys[key]
	if !ok {
		return Options{}, errkind.New(errkind.Invalid, fmt.Sprintf("%q isn't an option", key))
	}
	var on bool
	if err := json.Unmarshal(value, &on); err != nil {
		return Options{}, errkind.New(errkind.Invalid, key+" takes true or false")
	}
	s.mu.Lock()
	err := s.store.SetOption(store.Option{
		Key: key, Value: json.RawMessage(fmt.Sprint(on)), ChangedAt: time.Now().UnixMilli(), ChangedBy: string(by),
	})
	if err == nil {
		*field(&s.cur) = on
	}
	out := s.cur
	s.mu.Unlock()
	if err != nil {
		return Options{}, err
	}
	if s.changed != nil {
		s.changed(out)
	}
	return out, nil
}
