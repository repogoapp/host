package claude

import (
	"encoding/json"
	"testing"
)

// Every model that takes effort reports the one in force: a per-model
// setting, else the global one, else what the CLI applies with none set.
func TestCatalogReportsDefaultEffort(t *testing.T) {
	models := json.RawMessage(`{"models":[
		{"value":"opus","resolvedModel":"claude-opus-5-5","displayName":"Opus 5.5","supportsEffort":true,"supportedEffortLevels":["low","medium","high"]},
		{"value":"sonnet","resolvedModel":"claude-sonnet-5","displayName":"Sonnet 5","supportsEffort":true,"supportedEffortLevels":["low","medium","high"]},
		{"value":"haiku","resolvedModel":"claude-haiku-4-5","displayName":"Haiku 4.5"}]}`)

	for _, tc := range []struct {
		name, settings, wantOpus, wantSonnet string
	}{
		{"applied", `{"effective":{},"applied":{"effort":"high"}}`, "high", "high"},
		{"global", `{"effective":{"effortLevel":"low"},"applied":{"effort":"high"}}`, "low", "low"},
		{"per model", `{"effective":{"effortLevel":"low","modelSettings":{"claude-sonnet-5":{"effortLevel":"medium"}}}}`, "low", "medium"},
	} {
		got, err := catalogFrom(map[string]json.RawMessage{"models": models, "settings": json.RawMessage(tc.settings)})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if e := got.Models[0].DefaultEffort; e != tc.wantOpus {
			t.Errorf("%s: opus default effort = %q, want %q", tc.name, e, tc.wantOpus)
		}
		if e := got.Models[1].DefaultEffort; e != tc.wantSonnet {
			t.Errorf("%s: sonnet default effort = %q, want %q", tc.name, e, tc.wantSonnet)
		}
		if e := got.Models[2].DefaultEffort; e != "" {
			t.Errorf("%s: haiku takes no effort, default = %q", tc.name, e)
		}
	}
}

// A model set with a window the list does not carry still marks its entry,
// so the phone names it rather than showing "Default".
func TestCatalogMarksDefaultWithContext(t *testing.T) {
	models := json.RawMessage(`{"models":[
		{"value":"default","resolvedModel":"claude-opus-5-5","displayName":"Default (recommended)"},
		{"value":"opus","resolvedModel":"claude-opus-5-5","displayName":"Opus 5.5"},
		{"value":"sonnet","resolvedModel":"claude-sonnet-5-5","displayName":"Sonnet 5.5"}]}`)
	got, err := catalogFrom(map[string]json.RawMessage{
		"models": models, "settings": json.RawMessage(`{"effective":{"model":"opus[1m]"}}`)})
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range got.Models {
		if m.Default != (m.ID == "opus") {
			t.Errorf("%s default = %v", m.ID, m.Default)
		}
	}
}

// The catalog names the models, and tells two apart by the window the CLI wrote.
func TestCatalogKeepsTheCLIsNames(t *testing.T) {
	got, err := catalogFrom(map[string]json.RawMessage{"models": json.RawMessage(`{"models":[
		{"value":"opus","resolvedModel":"claude-opus-5-5","displayName":"Opus"},
		{"value":"opus[1m]","resolvedModel":"claude-opus-5-5[1m]","displayName":"Opus (1M context)"}]}`)})
	if err != nil {
		t.Fatal(err)
	}
	if got.Models[0].Name != "Opus" || got.Models[1].Name != "Opus (1M context)" {
		t.Errorf("names = %q, %q", got.Models[0].Name, got.Models[1].Name)
	}
}

// Every id the host has recorded off Claude transcripts, named as a phone shows it.
func TestModelName(t *testing.T) {
	var p Provider
	for id, want := range map[string]string{
		"claude-opus-5-5":            "Opus 5.5",
		"claude-opus-5":              "Opus 5",
		"claude-fable-5-1":           "Fable 5.1",
		"claude-haiku-4-5-20251001":  "Haiku 4.5",
		"claude-opus-5-5[1m]":        "Opus 5.5",
		"claude-3-5-sonnet-20241022": "Sonnet 3.5",
		"opus":                       "",
		"claude":                     "",
		"gpt-5.5":                    "",
		"":                           "",
	} {
		if got := p.ModelName(id); got != want {
			t.Errorf("ModelName(%q) = %q, want %q", id, got, want)
		}
	}
}
