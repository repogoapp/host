package codex

import "testing"

func TestCleanCodexText(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"browser complete alone", `::browser-complete{title="Verified full review and feedback"}`, ""},
		{"inbox line after prose", "Score: 79/100.\n\n::inbox-item{title=\"Gate ready\" summary=\"Two deposits\"}", "Score: 79/100."},
		{"realtime prefix keeps markdown", "::codex-realtime-inline{}\n## Plan\n- one", "## Plan\n- one"},
		{"indented marker line", "Done.\n   ::git-commit{cwd=\"/repo\"}\nNext.", "Done.\nNext."},
		{"follow-up becomes label", `Want more? :codex-followup[Run the tests]{prompt="Run the tests now."} or stop.`, "Want more? Run the tests or stop."},
		{"follow-up with braces in prompt", `:codex-followup[Fix it]{prompt="Use {x} and \"y\""}`, "Fix it"},
		{"file citation stays", `See :codex-file-citation{path="/repo/a.go" line_range_start="3"}.`, `See :codex-file-citation{path="/repo/a.go" line_range_start="3"}.`},
		{"marker in a fence stays", "```\n::browser-complete{title=\"x\"}\n:codex-followup[a]{prompt=\"b\"}\n```", "```\n::browser-complete{title=\"x\"}\n:codex-followup[a]{prompt=\"b\"}\n```"},
		{"after a fence markers go again", "```\ncode\n```\n::inbox-item{title=\"t\"}\nend", "```\ncode\n```\nend"},
		{"not a marker: text after it", `::browser-complete{title="x"} and more`, `::browser-complete{title="x"} and more`},
		{"not a marker: capital name", `::Note{a="b"}`, `::Note{a="b"}`},
		{"ipv6 and colons stay", "Bind to :: or ::1, ratio 2::3.", "Bind to :: or ::1, ratio 2::3."},
		{"unfinished follow-up stays", "Try :codex-followup[Run", "Try :codex-followup[Run"},
		{"follow-up with no attributes stays", "Try :codex-followup[Run] now", "Try :codex-followup[Run] now"},
		{"empty follow-up label stays", `:codex-followup[]{prompt="x"}`, `:codex-followup[]{prompt="x"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := cleanCodexText(tc.in); got != tc.want {
				t.Errorf("cleanCodexText(%q)\n got %q\nwant %q", tc.in, got, tc.want)
			}
		})
	}
}

// A message streamed in pieces shows the same text as the whole message,
// wherever the deltas split.
func TestMarkerFilterStreaming(t *testing.T) {
	messages := []string{
		`::browser-complete{title="Verified full review and feedback"}`,
		"Score: 79/100.\n\n::inbox-item{title=\"Gate ready\" summary=\"Two deposits\"}\n",
		"::codex-realtime-inline{}\n## Plan\n- one\n",
		`Want more? :codex-followup[Run the tests]{prompt="Run the tests now."} or stop.`,
		"```\n::browser-complete{title=\"x\"}\n```\n::git-push{}\nend: done:: ok:",
		"Line one\n: a colon line\n::not a marker\nlast",
		"Try :codex-followup[Run",
	}
	for _, msg := range messages {
		var whole markerFilter
		want := whole.push(msg) + whole.flush()
		for size := 1; size <= len(msg); size++ {
			var f markerFilter
			got := ""
			for i := 0; i < len(msg); i += size {
				got += f.push(msg[i:min(i+size, len(msg))])
			}
			got += f.flush()
			if got != want {
				t.Fatalf("%q in %d-byte deltas\n got %q\nwant %q", msg, size, got, want)
			}
		}
	}
}

// Plain text streams through without waiting for the line to end.
func TestMarkerFilterSendsPlainTextAtOnce(t *testing.T) {
	var f markerFilter
	if got := f.push("The host already"); got != "The host already" {
		t.Fatalf("plain text held: %q", got)
	}
	if got := f.push(" supplies a diff\n::"); got != " supplies a diff\n" {
		t.Fatalf("got %q", got)
	}
	if got := f.push(`browser-complete{title="x"}`); got != "" {
		t.Fatalf("a marker line leaked: %q", got)
	}
	if got := f.flush(); got != "" {
		t.Fatalf("flush sent %q", got)
	}
}
