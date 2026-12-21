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

func TestOptions(t *testing.T) {
	m := &memStore{rows: map[string]store.Option{"retired": {Key: "retired", Value: json.RawMessage("true")}}}
	var heard []Options
	s := New(m, func(o Options) { heard = append(heard, o) })
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	if s.ExternalMCP() {
		t.Fatal("external_mcp defaults on; anything public must default off")
	}
	if _, err := s.Set("nope", json.RawMessage("true"), "phone"); err == nil {
		t.Fatal("an unregistered key was saved")
	}
	if _, err := s.Set(KeyExternalMCP, json.RawMessage(`"yes"`), "phone"); err == nil {
		t.Fatal("a string was saved for a bool")
	}
	got, err := s.Set(KeyExternalMCP, json.RawMessage("true"), "phone")
	if err != nil || !got.ExternalMCP || !s.ExternalMCP() {
		t.Fatalf("Set = %+v, %v", got, err)
	}
	if len(heard) != 1 || !heard[0].ExternalMCP {
		t.Fatalf("heard %+v, want one change with external_mcp on", heard)
	}
	if row := m.rows[KeyExternalMCP]; row.ChangedBy != "phone" || string(row.Value) != "true" {
		t.Fatalf("saved %+v", row)
	}
	// A restart reads it back.
	again := New(m, nil)
	if err := again.Load(); err != nil || !again.ExternalMCP() {
		t.Fatalf("after restart ExternalMCP = %v", again.ExternalMCP())
	}
}
