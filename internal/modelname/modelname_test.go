package modelname

import (
	"slices"
	"strings"
	"testing"
)

func TestDisplay(t *testing.T) {
	for in, want := range map[string]string{
		"Opus (1M context)": "Opus",
		"Opus 5.5 with 1M context · Best for everyday, complex tasks": "Opus 5.5 · Best for everyday, complex tasks",
		"Sonnet (200k context)":      "Sonnet",
		"Fable":                      "Fable",
		"Default (recommended)":      "Default",
		"Orchestrator (Neon)":        "Orchestrator Neon",
		"Claude Opus 4.6 (Thinking)": "Claude Opus 4.6 Thinking",
		"  Gemini   4 Neon ":         "Gemini 4 Neon",
		"(1M context)":               "1M context",
		"":                           "",
	} {
		if got := Display(in); got != want {
			t.Errorf("Display(%q) = %q, want %q", in, got, want)
		}
	}
}

func unique(t *testing.T, models []Model, want ...string) {
	t.Helper()
	got := Unique(models)
	if !slices.Equal(got, want) {
		t.Fatalf("Unique = %q, want %q", got, want)
	}
	for _, n := range got {
		if strings.Contains(n, "(") {
			t.Errorf("%q has a parenthesis, where a 1.0.9 phone cuts it", n)
		}
	}
	// A list named twice, by the adapter and then on its way out, reads the same.
	again := slices.Clone(models)
	for i := range again {
		again[i].Name = got[i]
	}
	if twice := Unique(again); !slices.Equal(twice, got) {
		t.Errorf("Unique twice = %q, want %q", twice, got)
	}
}

// Three Antigravity models that a phone cutting names at "(" shows as one.
func TestUniqueOrchestrators(t *testing.T) {
	unique(t, []Model{
		{ID: "gemini-pro-orchestrator-neon", Name: "Orchestrator (Neon)"},
		{ID: "gemini-pro-orchestrator", Name: "Orchestrator (Carbon)"},
		{ID: "gemini-pro-orchestrator-argon", Name: "Orchestrator (Argon)"},
	}, "Orchestrator Neon", "Orchestrator Carbon", "Orchestrator Argon")
}

func TestUniqueKeepsContextWhenItIsTheDifference(t *testing.T) {
	unique(t, []Model{
		{ID: "opus", Name: "Opus"},
		{ID: "opus[1m]", Name: "Opus (1M context)"},
		{ID: "sonnet", Name: "Sonnet (1M context)"},
	}, "Opus", "Opus 1M context", "Sonnet")
}

func TestUniqueFallsBackToID(t *testing.T) {
	unique(t, []Model{
		{ID: "a-1", Name: "Same"}, {ID: "a-2", Name: "same"}, {ID: "b", Name: "Other"},
	}, "Same a-1", "same a-2", "Other")
	// An id is unwrapped like a name, and a nameless pair reads as its ids.
	unique(t, []Model{
		{ID: "x (beta)", Name: "Same"}, {ID: "y", Name: "Same"}, {ID: "p"}, {ID: "q"},
	}, "Same x beta", "Same y", "p", "q")
}

// Keeping the note can match a third model's name: those two take their ids.
func TestUniqueWhenTheNoteMatchesAThird(t *testing.T) {
	unique(t, []Model{
		{ID: "opus", Name: "Opus"},
		{ID: "opus[1m]", Name: "Opus (1M context)"},
		{ID: "opus-1m", Name: "Opus 1M context"},
	}, "Opus", "Opus 1M context opus[1m]", "Opus 1M context opus-1m")
}

func TestUniqueIgnoresHidden(t *testing.T) {
	unique(t, []Model{
		{ID: "default", Name: "Opus (1M context)", Hidden: true},
		{ID: "opus", Name: "Opus"},
	}, "Opus", "Opus")
	unique(t, []Model{
		{ID: "default", Name: "Opus", Hidden: true},
		{ID: "opus", Name: "Opus"},
		{ID: "opus[1m]", Name: "Opus (1M context)"},
	}, "Opus", "Opus", "Opus 1M context")
}
