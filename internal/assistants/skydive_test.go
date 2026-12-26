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

// The launcher as read off a Mac: expanded, shrunk to its pill, voice off.
func TestLauncher(t *testing.T) {
	for _, c := range []struct {
		name, shows string
		muted, busy bool
		lines       lines
	}{
		{"unreadable", "", false, false, lines{}},
		{"listening", "0\tInstructions\t\n1\tMute microphone\tListening\n1\tStop Skydive\t\n", false, false, lines{}},
		{"muted", "0\tInstructions\tng\n1\tUnmute microphone\tMicrophone muted\n", true, false, lines{heard: "ng"}},
		{"pill", "1\tExpand voice input\tListening\n1\tStop Skydive\t\n1\tExpand voice input\tListening\n", false, false, lines{}},
		{"muted pill", "1\tExpand voice input\tMicrophone muted\n", true, false, lines{}},
		{"pill on a step", "1\tExpand voice input\tWorking\n1\tExpand voice input\tResearch flights\n", false, true,
			lines{action: "Research flights"}},
		{"working", "1\tMute microphone\tWorking…\n", false, true, lines{}},
		{"voice off", "1\tSpeak to Skydive\t\n1\tStop Skydive\t\n", false, false, lines{}},
		{"connecting", "1\tCancel voice connection\tStarting voice…\n", false, false, lines{}},
	} {
		w := parseWindow(c.shows)
		if got := launcherMuted(w); got != c.muted {
			t.Errorf("%s: muted %t", c.name, got)
		}
		if got := launcherBusy(w); got != c.busy {
			t.Errorf("%s: busy %t", c.name, got)
		}
		if got := launcherLines(w); got != c.lines {
			t.Errorf("%s: lines %+v, want %+v", c.name, got, c.lines)
		}
	}
	if w := parseWindow("0\tMute microphone\t\n"); w.button(skydiveMute) {
		t.Error("text with a button's label read as the button")
	}
}

// The usage line and its Continue, as the launcher listed them on 12-25.
func TestLauncherPause(t *testing.T) {
	paused := "0\tControl computer\t\n0\tInstructions\t\n1\tStop Skydive\t\n1\tSpeak to Skydive\t\n" +
		"0\tUsage\tPaused · 24% of weekly limit left\n1\tContinue\t\n"
	if message, ok := launcherPause(parseWindow(paused)); !ok || message != "Paused · 24% of weekly limit left" {
		t.Fatalf("paused launcher read %q, %v", message, ok)
	}
	for name, shows := range map[string]string{
		"running":           "1\tStop Skydive\t\n1\tMute microphone\tListening\n",
		"a usage line only": "0\tUsage\t62% of weekly limit left\n",
		"a Continue only":   "1\tContinue\t\n",
		"blank":             "",
	} {
		if message, ok := launcherPause(parseWindow(shows)); ok {
			t.Errorf("%s reads as paused: %q", name, message)
		}
	}
}
