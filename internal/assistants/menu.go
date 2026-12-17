package assistants

import (
	"errors"
	"strings"

	"github.com/repogoapp/host/internal/errkind"
)

// errNoButton is an app showing no button by that description.
var errNoButton = errors.New("no such button")

// ErrNotTrusted is a menu read or press without the Accessibility permission.
var ErrNotTrusted = errkind.New(errkind.Denied, "controlling assistants needs Accessibility: allow RepoGo in System Settings › Privacy & Security › Accessibility")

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
