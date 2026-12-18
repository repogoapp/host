package permissions

import (
	"strings"
	"testing"
)

func TestAppControlBySetting(t *testing.T) {
	for _, c := range []struct{ version, setting string }{
		{"26.4", "› Accessibility,"},
		{"27.0", "› Device Control and Data Access,"},
		{"27.2.1", "› Device Control and Data Access,"},
		{"27.3", "› System & App Protection Override,"},
		{"28.0", "› System & App Protection Override,"},
	} {
		got := appControl(c.version, true, "Skydive and ChatGPT")
		if !strings.HasPrefix(got, "On the Mac: System Settings") || !strings.Contains(got, c.setting) || !strings.Contains(got, "turn on RepoGo Host to control Skydive and ChatGPT") && !strings.Contains(got, "let it control Skydive and ChatGPT") {
			t.Errorf("%s: %q", c.version, got)
		}
	}
}

func TestAppControlSteps(t *testing.T) {
	if got := appControl("27.3", true, "windows"); !strings.Contains(got, "click +, choose RepoGo Host under Recently Requested") {
		t.Errorf("27.3 should point at Recently Requested: %q", got)
	}
	if got := appControl("26.4", true, "windows"); !strings.Contains(got, "~/.repogo/RepoGo Host.app") {
		t.Errorf("a listed setting should say where the app is: %q", got)
	}
	got := appControl("26.4", false, "windows")
	if strings.Contains(got, "RepoGo Host") || !strings.Contains(got, "turn on the app you started RepoGo from (such as Terminal) to control windows") {
		t.Errorf("a bare binary should name what started it: %q", got)
	}
}
