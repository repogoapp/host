package assistants

import (
	"context"
	"testing"
	"time"
)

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
		"Microphone muted":      true,
		"Recall the Boppr page": false, "Loading results…": false,
	} {
		if skydiveStatus(text) != status {
			t.Errorf("%q: status %t, want %t", text, !status, status)
		}
	}
}

// A pill that opens with its voice off has Start Voice pressed; one that
// starts by itself doesn't.
func TestVoiceOn(t *testing.T) {
	for _, own := range []bool{true, false} {
		began, presses, listening := time.Now(), 0, false
		status := func(context.Context) (State, error) {
			switch since := time.Since(began); {
			case listening || own && since > voiceGrace/2:
				return Listening, nil
			case since < voiceGrace/5:
				return Closed, nil
			}
			return Open, nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		// The first press comes too early to count.
		err := voiceOn(ctx, status, func() error { presses++; listening = presses == 2; return nil })
		want := 2
		if own {
			want = 0
		}
		if err != nil || presses != want {
			t.Errorf("starts by itself %t: %d presses, want %d; %v", own, presses, want, err)
		}
	}
}
