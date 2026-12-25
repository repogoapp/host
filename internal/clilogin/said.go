package clilogin

import (
	"regexp"
	"strings"
	"unicode"

	"github.com/repogoapp/host/internal/redact"
)

const (
	// maxSaid is how much of a CLI's error a phone is shown, in characters.
	maxSaid = 200
	hidden  = "…"
)

var (
	links = regexp.MustCompile(`[a-zA-Z][a-zA-Z0-9+.-]*://\S+`)
	// pieces are runs long enough to be part of a code, not ordinary words.
	pieces = regexp.MustCompile(`[A-Za-z0-9_-]{6,}`)
	words  = regexp.MustCompile(`\pL{3,}`)
)

// scrub is a line a CLI printed without what the user pasted, whole or in
// part, any link, or anything shaped like a key.
func scrub(line, pasted string) string {
	if pasted != "" {
		line = strings.ReplaceAll(line, pasted, hidden)
	}
	line = redact.Text(links.ReplaceAllString(line, hidden))
	secret := pieces.FindAllString(pasted, -1)
	return pieces.ReplaceAllStringFunc(line, func(run string) string {
		if strings.Contains(pasted, run) {
			return hidden
		}
		for _, piece := range secret {
			if strings.Contains(run, piece) {
				return hidden
			}
		}
		return run
	})
}

// failure is a scrubbed last line as the reason a sign-in failed; nil when it
// says nothing.
func failure(line string) error {
	if strings.Contains(strings.ToLower(line), "keychain") {
		return ErrNotSaved
	}
	line = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, line))
	if !words.MatchString(line) {
		return nil
	}
	if r := []rune(line); len(r) > maxSaid {
		line = string(r[:maxSaid]) + hidden
	}
	return ErrRefused.Errorf("%s", line)
}
