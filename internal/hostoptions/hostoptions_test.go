package hostoptions

import (
	"encoding/json"
	"testing"

	"github.com/repogoapp/host/internal/store"
)

type memStore struct{ rows map[string]store.Option }

func (m *memStore) Options() ([]store.Option, error) {
	var out []store.Option
	for _, o := range m.rows {
		out = append(out, o)
	}
	return out, nil
}

func (m *memStore) SetOption(o store.Option) error { m.rows[o.Key] = o; return nil }

// An option that lets in people outside must not ship switched on.
func TestOnlyTheseDefaultOn(t *testing.T) {
	want := map[string]bool{KeyRelay: true, KeyTailscale: true, KeyNotifications: true, KeyUpdates: true}
	s := New(&memStore{}, nil, nil)
	for key := range registered {
		if s.On(key) != want[key] {
			t.Errorf("%s defaults to %t", key, s.On(key))
		}
	}
}

func TestOptions(t *testing.T) {
	m := &memStore{rows: map[string]store.Option{"retired": {Key: "retired", Value: json.RawMessage("true")}}}
	var heard []Options
	s := New(m, nil, func(o Options) { heard = append(heard, o) })
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set("nope", json.RawMessage("true"), Setter{Device: "phone", Local: true}); err == nil {
		t.Fatal("an unregistered key was saved")
	}
	if _, err := s.Set(KeyExternalMCP, json.RawMessage(`"yes"`), Setter{Device: "phone"}); err == nil {
		t.Fatal("a string was saved for a bool")
	}
	if _, err := s.Set(KeyExternalMCP, json.RawMessage("true"), Setter{Local: true}); err == nil {
		t.Fatal("a program on the machine published it")
	}
	if _, err := s.Set(KeyPublicPlugins, json.RawMessage("true"), Setter{Local: true}); err == nil {
		t.Fatal("a program on the machine published the plugins")
	}
	next := s.Next()
	got, err := s.Set(KeyExternalMCP, json.RawMessage("true"), Setter{Device: "phone"})
	if err != nil || !got.ExternalMCP || !s.On(KeyExternalMCP) {
		t.Fatalf("Set = %+v, %v", got, err)
	}
	select {
	case <-next:
	default:
		t.Fatal("Next stayed open through a change")
	}
	if len(heard) != 1 || !heard[0].ExternalMCP {
		t.Fatalf("heard %+v, want one change with external_mcp on", heard)
	}
	if row := m.rows[KeyExternalMCP]; row.ChangedBy != "phone" || string(row.Value) != "true" {
		t.Fatalf("saved %+v", row)
	}
	// A restart reads it back.
	again := New(m, nil, nil)
	if err := again.Load(); err != nil || !again.On(KeyExternalMCP) {
		t.Fatal("a restart lost external_mcp")
	}
}

func TestRoutes(t *testing.T) {
	m := &memStore{rows: map[string]store.Option{}}
	s := New(m, map[string]bool{KeyTailscale: false}, nil)
	off, on := json.RawMessage("false"), json.RawMessage("true")
	if _, err := s.Set(KeyRelay, off, Setter{Local: true}); err == nil || !s.On(KeyRelay) {
		t.Fatal("the last way in was turned off")
	}
	if _, err := s.Set(KeyLAN, on, Setter{Local: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set(KeyRelay, off, Setter{Local: true}); err != nil || s.On(KeyRelay) {
		t.Fatalf("relay stayed on with the LAN serving: %v", err)
	}
	// A phone turns off any way in but its own.
	if _, err := s.Set(KeyRelay, on, Setter{Device: "phone", Route: KeyLAN}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Set(KeyLAN, off, Setter{Device: "phone", Route: KeyLAN}); err == nil || !s.On(KeyLAN) {
		t.Fatal("a phone turned off the connection it was on")
	}
	if _, err := s.Set(KeyRelay, off, Setter{Device: "phone", Route: KeyLAN}); err != nil {
		t.Fatal(err)
	}
	// What's saved wins over a default handed in.
	again := New(m, map[string]bool{KeyLAN: false}, nil)
	if err := again.Load(); err != nil || !again.On(KeyLAN) || again.On(KeyRelay) {
		t.Fatalf("after a restart lan %t, relay %t, %v", again.On(KeyLAN), again.On(KeyRelay), err)
	}
}
