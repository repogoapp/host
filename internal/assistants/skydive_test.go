package assistants

import "testing"

// The menus are what Skydive showed in each state.
func TestSkydiveState(t *testing.T) {
	cases := []struct {
		name string
		menu string
		want State
	}{
		{"closed", "1\tShow Composer\n1\tStart Voice\n0\tStop Skydive\n", Closed},
		{"listening", "1\tStop Skydive and Hide Composer\n1\tStop Voice\n1\tStop Skydive\n", Listening},
		{"stopped, composer up", "1\tHide Composer\n1\tStart Voice\n0\tStop Skydive\n", Open},
		{"muted", "1\tStop Skydive and Hide Composer\n1\tStart Voice\n1\tStop Skydive\n", Muted},
	}
	for _, c := range cases {
		if got, err := skydiveState(parseMenu(c.menu)); err != nil || got != c.want {
			t.Errorf("%s: got %s, %v; want %s", c.name, got, err, c.want)
		}
	}
	// A menu it doesn't know isn't read as closed.
	if got, err := skydiveState(parseMenu("1\tStart Voice\n0\tStop Skydive\n")); err == nil {
		t.Errorf("renamed menu: got %s, want an error", got)
	}
}

func TestSkydiveStatusAndReadable(t *testing.T) {
	for text, status := range map[string]bool{
		"Listening": true, "Working": true, "Connecting…": true, "Starting voice…": true, "Talk or type": true,
		"Recall the Boppr page": false, "Loading results…": false,
	} {
		if skydiveStatus(text) != status {
			t.Errorf("%q: status %t, want %t", text, !status, status)
		}
	}
	if got := readable("The Moon is mostly gray\n•\n·"); got != "The Moon is mostly gray" {
		t.Errorf("readable: %q", got)
	}
}
