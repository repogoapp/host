// Package modelname turns the model names agent CLIs report into what a phone
// shows. Every agent's names pass through here, so one rule holds for all:
// a note that doesn't name the model is dropped ("Opus (1M context)" reads
// "Opus", "Default (recommended)" reads "Default"), and any other
// parenthetical is kept as words ("Orchestrator (Neon)" reads "Orchestrator
// Neon"), because it often is what tells two models apart.
//
// Names leave the host without "(": phones up to 1.0.9 cut a name at its
// first "(", which shows three Antigravity models as three "Orchestrator"
// rows.
package modelname

import (
	"regexp"
	"strings"
)

// contextNote is what a CLI writes into a label that doesn't name the model:
// the window size ("Opus (1M context)", "Opus 5.5 with 1M context · …") and
// a pick of its own ("Default (recommended)").
var contextNote = regexp.MustCompile(`(?i)\s*(\([^)]*\bcontext\)|\bwith [\d.]+[km] context\b|\((recommended|default)\))`)

// Display is what a phone shows for one model name: without a context note,
// its parentheses unwrapped, its spaces collapsed. A name that would read
// empty keeps its own words.
func Display(name string) string {
	if out := unwrap(contextNote.ReplaceAllString(name, "")); out != "" {
		return out
	}
	return unwrap(name)
}

// unwrap writes a name's parentheses as plain words.
func unwrap(name string) string {
	name = strings.NewReplacer("(", " ", ")", " ").Replace(name)
	return strings.Join(strings.Fields(name), " ")
}

// Model is one entry of an agent's list, as Unique reads it.
type Model struct {
	ID, Name string
	// Hidden entries are named but never force a listed one to change.
	Hidden bool
}

// Unique is Display for one agent's list, with no two listed names alike:
// those that would match keep their context note as words, and those that
// still match end with their id.
func Unique(models []Model) []string {
	out := make([]string, len(models))
	for i, m := range models {
		out[i] = Display(m.Name)
	}
	for _, i := range matching(models, out) {
		out[i] = unwrap(models[i].Name)
	}
	for _, i := range matching(models, out) {
		out[i] = unwrap(out[i] + " " + models[i].ID)
	}
	return out
}

// matching is the listed models whose name is also another's, whatever the case.
func matching(models []Model, names []string) []int {
	count := map[string]int{}
	for i, m := range models {
		if !m.Hidden {
			count[strings.ToLower(names[i])]++
		}
	}
	var out []int
	for i, m := range models {
		if !m.Hidden && count[strings.ToLower(names[i])] > 1 {
			out = append(out, i)
		}
	}
	return out
}
