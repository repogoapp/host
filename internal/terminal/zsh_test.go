package terminal

import (
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runZsh starts an interactive login zsh as a RepoGo console does, in a
// home holding files, and answers what it prints for report.
func runZsh(t *testing.T, files map[string]string, report string) string {
	t.Helper()
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("no zsh")
	}
	home := t.TempDir()
	for name, body := range files {
		path := filepath.Join(home, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("ZDOTDIR", "")
	m := &Manager{ShellDir: filepath.Join(t.TempDir(), "shell"), log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	cmd := exec.Command(zsh, "-l", "-i", "-c", report)
	cmd.Env = append(append(Environ(nil), ptyEnv...), m.shellEnv(zsh)...)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("zsh: %v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

const zshReport = `print -r -- "$PROMPT|$ENV_RAN|$PROFILE_RAN|$RC_RAN|$LOGIN_RAN|${ZDOTDIR-unset}|${REPOGO_USER_ZDOTDIR-unset}"`

func TestZshRunsTheUsersFilesAndShortensThePrompt(t *testing.T) {
	got := runZsh(t, map[string]string{
		".zshenv":   "ENV_RAN=1",
		".zprofile": "PROFILE_RAN=1",
		".zshrc":    "RC_RAN=1; PROMPT='long %n@%m '",
		".zlogin":   "LOGIN_RAN=1",
	}, zshReport)
	if want := "%1~ %# |1|1|1|1|unset|unset"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestZshFollowsAZdotdirTheUsersZshenvSets(t *testing.T) {
	got := runZsh(t, map[string]string{
		".zshenv":             "ENV_RAN=1; ZDOTDIR=$HOME/.config/zsh",
		".config/zsh/.zshrc":  "RC_RAN=1",
		".config/zsh/.zlogin": "LOGIN_RAN=1",
	}, `print -r -- "$RC_RAN|$LOGIN_RAN|${ZDOTDIR:t}"`)
	if want := "1|1|zsh"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestZshKeepsAPromptThemeOrAnOptOut(t *testing.T) {
	if got := runZsh(t, map[string]string{".zshrc": "p10k() { :; }; PROMPT='themed '"}, `print -r -- "$PROMPT"`); got != "themed" {
		t.Errorf("Powerlevel10k: %q", got)
	}
	if got := runZsh(t, map[string]string{".zshrc": "REPOGO_KEEP_PROMPT=1; PROMPT='mine '"}, `print -r -- "$PROMPT"`); got != "mine" {
		t.Errorf("opt-out: %q", got)
	}
}

func TestShellEnvOnlyForZsh(t *testing.T) {
	m := &Manager{ShellDir: t.TempDir(), log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if env := m.shellEnv("/bin/bash"); env != nil {
		t.Errorf("bash: %q", env)
	}
	if env := (&Manager{}).shellEnv("/bin/zsh"); env != nil {
		t.Errorf("no ShellDir: %q", env)
	}
}
