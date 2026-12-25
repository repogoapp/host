package clilogin

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestScrubKeepsThePastedCodeOut(t *testing.T) {
	const pasted = "abcDEF123456_xyz#stateSECRET987"
	for _, line := range []string{
		"bad code " + pasted,
		"bad code abcDEF123456_xyz",
		"bad state=stateSECRET987.",
		"bad code abcDEF1234...",
		"bad code %23stateSECRET987",
		"see https://example.com/cb?code=abcDEF123456_xyz",
	} {
		got := scrub(line, pasted)
		if strings.Contains(got, "abcDEF") || strings.Contains(got, "SECRET") || strings.Contains(got, "example.com") {
			t.Errorf("scrub(%q) = %q", line, got)
		}
	}
	if got := scrub("Login failed: network unreachable", pasted); got != "Login failed: network unreachable" {
		t.Errorf("an ordinary line became %q", got)
	}
}

func TestFailureNeedsWordsAndIsCapped(t *testing.T) {
	for _, line := range []string{"", "}", "…", "> "} {
		if err := failure(line); err != nil {
			t.Errorf("failure(%q) = %v", line, err)
		}
	}
	if err := failure(strings.Repeat("word ", 200)); len([]rune(err.Error())) > maxSaid+20 {
		t.Errorf("a long line kept %d characters", len(err.Error()))
	}
}

// The user answers after the prompt has paused, so the error lands on its line.
func TestARefusalIsTheCLIsLineWithoutItsPromptOrTheCode(t *testing.T) {
	for code, want := range map[string]string{
		"wrong":              "sign-in: Login failed: bad code",
		"echo-secret-123456": "sign-in: Login failed: … at …",
		"silent":             "exit status 1",
	} {
		l := Logins{Log: quiet()}
		s, _ := spec(t, "paste", make(chan bool, 1))
		// Start returns once the prompt has paused, as it has for a user.
		link := s.Read
		s.Read = func(line string, c *Code) bool {
			link(line, c)
			return strings.HasPrefix(line, "Paste code")
		}
		if _, err := l.Start("cli", s); err != nil {
			t.Fatal(err)
		}
		err := l.Complete(context.Background(), "cli", code)
		if err == nil || err.Error() != want || errors.Is(err, ErrRefused) != (code != "silent") {
			t.Errorf("Complete(%q) = %v, want %q", code, err, want)
		}
	}
}

func TestAStoppedSignInHasNoReason(t *testing.T) {
	l := Logins{Log: quiet(), Grace: time.Millisecond}
	s, _ := spec(t, "device", nil)
	ended := make(chan error, 1)
	s.OnEnd = func(err error) { ended <- err }
	if _, err := l.Start("cli", s); err != nil {
		t.Fatal(err)
	}
	l.Cancel("cli")
	if err := <-ended; err == nil || errors.Is(err, ErrRefused) {
		t.Fatalf("OnEnd = %v", err)
	}
}
