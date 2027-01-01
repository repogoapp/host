package plugins

import (
	"context"
	"strconv"

	"github.com/repogoapp/host/internal/tunnel"
	"github.com/repogoapp/host/tunnelwire"
)

// ServedMethod is an environment plugin's method that answers HTTP, with the
// URL of each address it opted into.
type ServedMethod struct {
	Plugin string `json:"plugin"`
	// Method is named within the plugin.
	Method string      `json:"method"`
	Effect string      `json:"effect"`
	URLs   []MethodURL `json:"urls"`
}

// MethodURL is one address a method answers at.
type MethodURL struct {
	Address Address `json:"address"`
	URL     string  `json:"url"`
	// Key: callers send the plugin's key as Authorization: Bearer.
	Key bool `json:"key"`
	// Off: the user hasn't let plugins answer the public address, so this URL
	// answers 404 until they do.
	Off bool `json:"off,omitempty"`
}

// Served is every environment plugin method that answers HTTP, or only
// plugin's when it's set, with its URLs.
func (s *Service) Served(ctx context.Context, plugin string) ([]ServedMethod, error) {
	_, found, err := s.served(ctx)
	if err != nil {
		return nil, err
	}
	bases := s.urlBases()
	out := []ServedMethod{}
	for _, p := range found {
		if plugin != "" && p.Name != plugin {
			continue
		}
		for _, m := range p.Methods {
			if urls := methodURLs(bases, p.Name, m); len(urls) > 0 {
				out = append(out, ServedMethod{Plugin: p.Name, Method: within(p.Name, m.Name), Effect: m.Effect, URLs: urls})
			}
		}
	}
	return out, nil
}

// urlBases is where this environment's plugin methods answer HTTP, by address;
// the device address only while its listener has a port.
type urlBases struct {
	at        map[Address]string
	publicOff bool
}

func (s *Service) urlBases() urlBases {
	bases := urlBases{
		at:        map[Address]string{Public: "https://" + tunnelwire.EnvLabel(s.cfg.HostID()) + "." + tunnel.Domain},
		publicOff: !s.publicOn(),
	}
	if s.cfg.DevicePort != 0 {
		bases.at[Device] = "http://127.0.0.1:" + strconv.Itoa(s.cfg.DevicePort)
	}
	return bases
}

// methodURLs is each address a method is served at: one it opted into,
// unless it streams or asks first, which HTTP never serves.
func methodURLs(bases urlBases, plugin string, m manifestMethod) []MethodURL {
	var out []MethodURL
	for _, at := range []Address{Device, Public} {
		if base := bases.at[at]; base != "" && open(m.HTTP[at], m.Stream, m.Approve) {
			out = append(out, MethodURL{Address: at, URL: base + "/" + plugin + "/" + within(plugin, m.Name), Key: m.HTTP[at] == httpKey, Off: at == Public && bases.publicOff})
		}
	}
	return out
}
