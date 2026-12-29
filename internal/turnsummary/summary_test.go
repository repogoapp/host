package turnsummary

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTextTakesTheRecapElseTheOpening(t *testing.T) {
	cases := []struct{ name, message, want string }{
		{"recap last", "Built it.\n\n<recap>\nThe parser `turnsummary` **landed**.\nTests pass.\n</recap>", "The parser turnsummary landed. Tests pass."},
		{"recap on one line", "Built it.\n<recap>Renamed the column.</recap>\n", "Renamed the column."},
		{"recap then ui fence", "Done.\n\n<recap>Renamed the column.</recap>\n\n```ui\n<List>\n  <Item label=\"<recap>\"/>\n</List>\n```\n", "Renamed the column."},
		{"recap left open", "Done.\n\n<recap>Renamed it.\n\n```ui\n<Text>hi</Text>\n```", "Renamed it."},
		{"recap then prose", "Answer.\n\n<recap>Early.</recap>\n\nSources:\n- [a](https://a.b)", "Early."},
		{"open recap then prose", "<recap>Early.\n\n```go\nx\n```\n\nMore.", "<recap>Early. More."},
		{"recap in code", "Look:\n\n```\n<recap>in code</recap>\n```", "Look:"},
		{"blockquote is prose", "Hi.\n\n> outer\n> > inner", "Hi. outer inner"},
		{"links and images", "See [the plan](https://x.y/p) and ![shot](a.png).", "See the plan and shot."},
		{"headings and lists", "## Title\n\n1. first\n* second", "first second"},
		{"only a heading", "## Title\n", "Title"},
		{"the first paragraph only", "Fixed the login bug; all of the tests pass.\n\nThe token was stale.", "Fixed the login bug; all of the tests pass."},
		{"a short opening takes the next", "Done.\n\nNothing is pushed.", "Done. Nothing is pushed."},
		{"a table ends it", "Two commits.\n\n| a | b |\n|---|---|\n\nMore.", "Two commits."},
		{"a table under its line", "Two commits:\n| a | b |\n|---|---|", "Two commits:"},
		{"a rule is passed over", "Done.\n\n---\n\nNothing is pushed.", "Done. Nothing is pushed."},
		{"only a table", "| a | b |", "| a | b |"},
		{"only a ui fence", "```ui\n<Text>hi</Text>\n```", ""},
		{"empty", "  \n", ""},
		{"unclosed fence", "Text.\n\n```ui\n<Text>", "Text."},
	}
	for _, c := range cases {
		if got := Text(c.message); got != c.want {
			t.Errorf("%s: Text = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestProseIsTheWholeMessage(t *testing.T) {
	if got := Prose("I need your phone for a moment, when you have it.\n\nOpen **Settings**.\n\n```sh\nls\n```"); got != "I need your phone for a moment, when you have it. Open Settings." {
		t.Fatalf("Prose = %q", got)
	}
}

func TestStripKeepsCardsAndUnrecappedText(t *testing.T) {
	cases := []struct{ name, message, want string }{
		{"recap last", "Built it.\n\n<recap>\nDone.\n</recap>\n", "Built it."},
		{"cards kept", "Built it.\n\n<recap>Done.</recap>\n\n```ui\n<Text>hi</Text>\n```\n", "Built it.\n\n```ui\n<Text>hi</Text>\n```"},
		{"only a recap", "<recap>Done.</recap>", ""},
		{"prose after", "Answer.\n\n<recap>Early.</recap>\n\nSources:\n- [a](https://a.b)", "Answer.\n\nSources:\n- [a](https://a.b)"},
		{"tag quoted inside", "Answer.\n\n<recap>\nNow a closed `</recap>` is stripped.\n</recap>\n\n```ui\n<Text>hi</Text>\n```", "Answer.\n\n```ui\n<Text>hi</Text>\n```"},
		{"open, prose after", "<recap>Early.\n\n```go\nx\n```", "<recap>Early.\n\n```go\nx\n```"},
		{"in code", "```md\n<recap>x</recap>\n```", "```md\n<recap>x</recap>\n```"},
		{"none", "Plain.", "Plain."},
	}
	for _, c := range cases {
		if got := Strip(c.message); got != c.want {
			t.Errorf("%s: Strip = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestVisibleHoldsTheRecapBackAndOnlyGrows(t *testing.T) {
	message := "Built it.\n\nMore detail.\n\n<recap>\nDone.\n</recap>\n"
	prev := ""
	for i := 1; i <= len(message); i++ {
		got := Visible(message[:i], false)
		if !strings.HasPrefix(got, prev) {
			t.Fatalf("at %d: %q does not extend %q", i, got, prev)
		}
		if strings.Contains(got, "<") {
			t.Fatalf("at %d: shows part of the tag: %q", i, got)
		}
		prev = got
	}
	if prev != "Built it.\n\nMore detail.\n\n" {
		t.Fatalf("mid-turn = %q", prev)
	}
	if got := Visible(message, true); got != "Built it.\n\nMore detail." {
		t.Fatalf("done = %q", got)
	}
	// A line that only looked like a tag is shown once it is not one.
	if got := Visible("A\n<re", false); got != "A\n" {
		t.Fatalf("partial = %q", got)
	}
	if got := Visible("A\n<rest", false); got != "A\n<rest" {
		t.Fatalf("not a tag = %q", got)
	}
	// Text after a closed recap is shown when the turn ends, the recap still not.
	if got := Visible("A.\n\n<recap>x</recap>\n\nSources.", true); got != "A.\n\nSources." {
		t.Fatalf("not last = %q", got)
	}
}

func TestTextCapsByRunes(t *testing.T) {
	got := Text("<recap>" + strings.Repeat("é🙂", MaxChars))
	if n := utf8.RuneCountInString(got); n != MaxChars || !strings.HasSuffix(got, "…") || !utf8.ValidString(got) {
		t.Fatalf("capped to %d runes, valid %v: …%q", n, utf8.ValidString(got), got[len(got)-12:])
	}
	if got := Text("short"); got != "short" {
		t.Fatalf("short = %q", got)
	}
}

func TestRecapClosingTheLastLine(t *testing.T) {
	cases := []struct{ name, message, rest, recap string }{
		{"after prose", "Hi! What can I help with? <recap>Ready to help.</recap>", "Hi! What can I help with?", "Ready to help."},
		{"after a paragraph", "Fixed it.\n\nTests pass. <recap>Fixed the bug; tests pass.</recap>\n", "Fixed it.\n\nTests pass.", "Fixed the bug; tests pass."},
		{"then ui fence", "Done. <recap>Renamed it.</recap>\n\n```ui\n<Text>hi</Text>\n```", "Done.\n\n```ui\n<Text>hi</Text>\n```", "Renamed it."},
		{"then go fence", "Done. <recap>Renamed it.</recap>\n\n```go\nx\n```", "", ""},
		{"prose after", "Done. <recap>Renamed it.</recap>\n\nMore.", "", ""},
		{"inline code", "Write `<recap>x</recap>`", "", ""},
		{"quoted, then real", "Use `<recap>` tags. <recap>Explained.</recap>", "Use `<recap>` tags.", "Explained."},
		{"in a fence", "```md\nA <recap>x</recap>\n```", "", ""},
	}
	for _, c := range cases {
		rest, recap, ok := Split(c.message)
		if c.recap == "" {
			if ok || rest != c.message {
				t.Errorf("%s: took %q, rest %q", c.name, recap, rest)
			}
			continue
		}
		if !ok || rest != c.rest || recap != c.recap {
			t.Errorf("%s: Split = %q, %q, %v; want %q, %q", c.name, rest, recap, ok, c.rest, c.recap)
		}
	}
}

func TestVisibleHoldsAnInlineRecapBack(t *testing.T) {
	message := "Hi! What can I help with? <recap>Ready to help.</recap>"
	prev := ""
	for i := 1; i <= len(message); i++ {
		got := Visible(message[:i], false)
		if !strings.HasPrefix(got, prev) {
			t.Fatalf("at %d: %q does not extend %q", i, got, prev)
		}
		if strings.Contains(got, "<") {
			t.Fatalf("at %d: shows part of the tag: %q", i, got)
		}
		prev = got
	}
	if got := Visible(message, true); got != "Hi! What can I help with?" {
		t.Fatalf("done = %q", got)
	}
	// Quoted in inline code, or not a tag after all, it shows.
	if got := Visible("Use `<recap>` tags", false); got != "Use `<recap>` tags" {
		t.Fatalf("quoted = %q", got)
	}
	if got := Visible("a <rest", false); got != "a <rest" {
		t.Fatalf("not a tag = %q", got)
	}
	// A mid-sentence tag that was not the recap shows when the turn ends.
	if got := Visible("See <recap>x</recap> here.", true); got != "See <recap>x</recap> here." {
		t.Fatalf("mid-sentence = %q", got)
	}
}
