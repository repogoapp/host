package assistants

import (
	"errors"
	"slices"
	"strings"

	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/permissions"
)

// errNoButton is an app showing no button by that description.
var errNoButton = errors.New("no such button")

// errNotTrusted is a read or press macOS refused, for want of permission to
// control the app. Its message is this Mac's steps, as phones show it.
func errNotTrusted() error {
	return errkind.New(errkind.Denied, permissions.AppControl(controlled))
}

// controlled is the apps assistants need control of, as the steps name them.
const controlled = "Skydive and ChatGPT"

// menu is one of an app's menu bar menus: each item's title and whether it
// can be pressed. Assistants with no public control are read and driven
// through their menus.
type menu map[string]bool

func (m menu) has(title string) bool { _, ok := m[title]; return ok }

// parseMenu reads "1\tStart Voice" lines: 1 if enabled, then the title.
func parseMenu(lines string) menu {
	m := menu{}
	for _, line := range strings.Split(lines, "\n") {
		on, title, ok := strings.Cut(line, "\t")
		if ok && title != "" {
			m[title] = on == "1"
		}
	}
	return m
}

// window is what an app's window shows: its described elements, in order.
type window []element

type element struct {
	button bool
	// label is its description, which holds still as value changes.
	label, value string
}

// button is whether the window shows a button with that label.
func (w window) button(label string) bool {
	return slices.ContainsFunc(w, func(e element) bool { return e.button && e.label == label })
}

// values are the texts of the elements with any of those labels, trimmed.
func (w window) values(labels ...string) []string {
	var out []string
	for _, e := range w {
		if slices.Contains(labels, e.label) {
			out = append(out, strings.TrimSpace(e.value))
		}
	}
	return out
}

// parseWindow reads "1\tMute microphone\tListening" lines: 1 for a button,
// its label, then its text.
func parseWindow(lines string) window {
	var w window
	for _, line := range strings.Split(lines, "\n") {
		if part := strings.SplitN(line, "\t", 3); len(part) == 3 {
			w = append(w, element{button: part[0] == "1", label: part[1], value: part[2]})
		}
	}
	return w
}
