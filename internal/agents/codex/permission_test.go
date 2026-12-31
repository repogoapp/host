package codex

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestScriptIsWhatThePersonWouldType(t *testing.T) {
	for sent, want := range map[string]string{
		`/bin/zsh -lc 'echo hi > a.txt'`:                 `echo hi > a.txt`,
		`/bin/zsh -c 'ls'`:                               `ls`,
		`/opt/homebrew/bin/bash -lc pwd`:                 `pwd`,
		`bash -lc "echo 'hi'"`:                           `echo 'hi'`,
		`/bin/zsh -lc 'echo '"'"'$HOME'"'"' && rm -r b'`: `echo '$HOME' && rm -r b`,
		"/bin/zsh -lc 'cd a\nrm -r b'":                   "cd a\nrm -r b",
		`rm -rf build`:                                   `rm -rf build`,
		// Not one quoted word, so all of it shows.
		`/bin/zsh -lc 'ls' && rm -rf build`:   `/bin/zsh -lc 'ls' && rm -rf build`,
		`/bin/zsh -lc 'ls'; rm -rf build`:     `/bin/zsh -lc 'ls'; rm -rf build`,
		`/bin/zsh -lc 'ls' extra`:             `/bin/zsh -lc 'ls' extra`,
		`/bin/zsh -lc "echo $(rm -rf build)"`: `/bin/zsh -lc "echo $(rm -rf build)"`,
		`/bin/zsh -lc 'ls`:                    `/bin/zsh -lc 'ls`,
		`/bin/zsh -lc ''`:                     `/bin/zsh -lc ''`,
		``:                                    ``,
	} {
		if got := script(sent); got != want {
			t.Errorf("script(%q) = %q, want %q", sent, got, want)
		}
	}
}

func TestAFileChangeNamesItsFile(t *testing.T) {
	for changes, want := range map[string]string{
		`[{"path":"/w/a.go","kind":{"type":"update"},"diff":""}]`:                                   "Editing a.go",
		`[{"path":"/w/new.go","kind":{"type":"add"},"diff":""}]`:                                    "Editing new.go",
		`[{"path":"/w/old.go","kind":{"type":"delete"},"diff":""}]`:                                 "Deleting old.go",
		`[{"path":"/w/a.go","kind":{"type":"update"}},{"path":"/w/b.go","kind":{"type":"delete"}}]`: "Editing 2 files",
		``: "Editing files",
	} {
		if got := changing(json.RawMessage(changes)); got != want {
			t.Errorf("changing(%s) = %q, want %q", changes, got, want)
		}
	}
}

func TestARuleNamesTheCommandItAllows(t *testing.T) {
	for want, argv := range map[string][]string{
		"npm test":        {"/bin/zsh", "-lc", "npm test"},
		"git push":        {"git", "push"},
		"/bin/zsh -lc":    {"/bin/zsh", "-lc"},
		"python3 -lc x.y": {"python3", "-lc", "x.y"},
	} {
		if got := amended(argv); got != want {
			t.Errorf("amended(%q) = %q, want %q", argv, got, want)
		}
	}
}

// Codex lists a no that stops the turn and leaves out the plain one, which it
// takes all the same. A list with its own keeps it.
func TestCodexAlwaysOffersAPlainNo(t *testing.T) {
	for sent, want := range map[string]string{
		`["accept","cancel"]`:                     "Yes · No · No, and stop",
		`["accept","acceptForSession"]`:           "Yes · Yes, and don't ask again this session · No",
		`["accept","decline","cancel"]`:           "Yes · No · No, and stop",
		`["accept","cancel","somethingBrandNew"]`: "Yes · No · No, and stop",
		`[]`: "Yes · Yes, and don't ask again this session · No · No, and stop",
	} {
		var available []json.RawMessage
		if err := json.Unmarshal([]byte(sent), &available); err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, d := range decisions(available, nil) {
			names = append(names, d.option.Name)
			if d.option.Name == "No" && d.reply != "decline" {
				t.Errorf("%s: No answers %v", sent, d.reply)
			}
		}
		if got := strings.Join(names, " · "); got != want {
			t.Errorf("%s offers %q, want %q", sent, got, want)
		}
	}
}
