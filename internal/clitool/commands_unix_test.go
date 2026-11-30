//go:build unix

package clitool

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWithoutDir(t *testing.T) {
	if got := withoutDir("/h/.local/bin:/usr/bin:/h/.local/bin:/bin", "/h/.local/bin"); got != "/usr/bin:/bin" {
		t.Fatalf("withoutDir = %q", got)
	}
}

// executable writes a script at path that prints out.
func executable(t *testing.T, path, out string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf '%s' '"+out+"'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestLinkCommandLinksAnInstallOffPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", "/nonexistent")
	target := filepath.Join(home, ".codex/packages/app-server-daemon/current/bin/codex")
	executable(t, target, "")
	s := Spec{Command: "codex", NativePaths: []string{".local/bin/codex"}, LinkFrom: []string{".codex/packages/app-server-daemon/current/bin/codex"}}

	link, got, err := linkCommand(s, home)
	if err != nil || got != target {
		t.Fatalf("linkCommand = %q, %v; want %q", got, err, target)
	}
	if dest, _ := os.Readlink(link); dest != target {
		t.Fatalf("link points at %q, want the current path %q", dest, target)
	}
	// Run again: the link is there, so nothing changes.
	if _, got, err := linkCommand(s, home); err != nil || got != "" {
		t.Fatalf("second run = %q, %v; want nothing", got, err)
	}
}

func TestLinkCommandLeavesTheUsersFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", "/nonexistent")
	executable(t, filepath.Join(home, ".claude/local/claude"), "")
	s := Spec{Command: "claude", NativePaths: []string{".local/bin/claude", ".claude/local/claude"}}

	// A broken link of the user's stays as it is.
	link := filepath.Join(home, ".local/bin/claude")
	os.MkdirAll(filepath.Dir(link), 0o755)
	if err := os.Symlink(filepath.Join(home, "gone"), link); err != nil {
		t.Fatal(err)
	}
	if _, got, err := linkCommand(s, home); err != nil || got != "" {
		t.Fatalf("linkCommand = %q, %v; want the user's link left", got, err)
	}
	if dest, _ := os.Readlink(link); dest != filepath.Join(home, "gone") {
		t.Fatalf("the user's link now points at %q", dest)
	}
}

func TestLinkCommandSkipsACommandOnPath(t *testing.T) {
	home := t.TempDir()
	onPath := filepath.Join(t.TempDir(), "codex")
	executable(t, onPath, "")
	t.Setenv("PATH", filepath.Dir(onPath))
	executable(t, filepath.Join(home, ".codex/packages/standalone/current/bin/codex"), "")
	s := Spec{Command: "codex", NativePaths: []string{".codex/packages/standalone/current/bin/codex"}}

	if _, got, err := linkCommand(s, home); err != nil || got != "" {
		t.Fatalf("linkCommand = %q, %v; want the PATH copy left to run", got, err)
	}
	if _, err := os.Lstat(filepath.Join(home, ".local/bin/codex")); err == nil {
		t.Fatal("linked a second codex")
	}
}

// loginShell writes a fake login shell named bash that prints, between
// loginPath's marks, path, or with path "" the PATH it was started with.
func loginShell(t *testing.T, banner, path string) string {
	t.Helper()
	shell := filepath.Join(t.TempDir(), "bash")
	out := "'" + path + "'"
	if path == "" {
		out = `"$PATH"`
	}
	script := "#!/bin/sh\necho '" + banner + "'\nprintf '\\037repogo-path\\037%s\\037repogo-path\\037\\n' " + out + "\n"
	if err := os.WriteFile(shell, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return shell
}

func TestEnsureShellPath(t *testing.T) {
	home := t.TempDir()
	os.MkdirAll(localBin(home), 0o755)
	// A login shell that sets root's PATH, as Debian's /etc/profile does,
	// and a profile that prints a banner.
	shell := loginShell(t, "Welcome!", "/usr/local/bin:/usr/bin:/bin")

	profile, err := ensureShellPath(context.Background(), home, shell)
	if err != nil || profile != filepath.Join(home, ".profile") {
		t.Fatalf("ensureShellPath = %q, %v; want ~/.profile", profile, err)
	}
	body, _ := os.ReadFile(profile)
	if !strings.Contains(string(body), pathMarker) || !strings.Contains(string(body), `$HOME/.local/bin`) {
		t.Fatalf("profile is %q", body)
	}
	// Once only: the marker is there, so a second start adds nothing.
	if again, err := ensureShellPath(context.Background(), home, shell); err != nil || again != "" {
		t.Fatalf("second run = %q, %v", again, err)
	}
	if n := strings.Count(string(must(os.ReadFile(profile))), pathMarker); n != 1 {
		t.Fatalf("marker %d times", n)
	}
}

// A shell that keeps the PATH it inherits must not be fooled by the host's
// own ~/.local/bin, which binfetch.OnPath put there.
func TestEnsureShellPathIgnoresTheHostsOwnPath(t *testing.T) {
	home := t.TempDir()
	bin := localBin(home)
	os.MkdirAll(bin, 0o755)
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	shell := loginShell(t, "", "")

	profile, err := ensureShellPath(context.Background(), home, shell)
	if err != nil || profile != filepath.Join(home, ".profile") {
		t.Fatalf("ensureShellPath = %q, %v; want ~/.profile", profile, err)
	}
}

func TestEnsureShellPathLeavesAShellThatHasIt(t *testing.T) {
	home := t.TempDir()
	os.MkdirAll(localBin(home), 0o755)
	os.WriteFile(filepath.Join(home, ".bash_profile"), []byte("# mine\n"), 0o644)
	shell := loginShell(t, "banner", "/usr/bin:"+localBin(home))

	if profile, err := ensureShellPath(context.Background(), home, shell); err != nil || profile != "" {
		t.Fatalf("ensureShellPath = %q, %v; want no change", profile, err)
	}
	if body, _ := os.ReadFile(filepath.Join(home, ".bash_profile")); string(body) != "# mine\n" {
		t.Fatalf(".bash_profile changed: %q", body)
	}
	if _, err := os.Stat(filepath.Join(home, ".profile")); err == nil {
		t.Fatal("made a .profile")
	}
}

func TestLoginProfile(t *testing.T) {
	home := t.TempDir()
	cases := map[string]string{"bash": ".profile", "zsh": ".zprofile", "sh": ".profile", "fish": ""}
	for shell, want := range cases {
		got := loginProfile(home, shell, "")
		if want == "" {
			if got != "" {
				t.Errorf("%s: %q, want none", shell, got)
			}
			continue
		}
		if got != filepath.Join(home, want) {
			t.Errorf("%s: %q, want %s", shell, got, want)
		}
	}
	os.WriteFile(filepath.Join(home, ".bash_profile"), nil, 0o644)
	if got := loginProfile(home, "bash", ""); got != filepath.Join(home, ".bash_profile") {
		t.Errorf("bash with .bash_profile: %q", got)
	}
	if got := loginProfile(home, "zsh", "/z"); got != "/z/.zprofile" {
		t.Errorf("zsh with ZDOTDIR: %q", got)
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// Codex's own install, linked or not, is Codex's to update and remove.
func TestALinkFromInstallIsNotOursToManage(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", "/nonexistent")
	release := filepath.Join(home, ".codex/packages/standalone/releases/1.0/bin/codex")
	executable(t, release, "")
	current := filepath.Join(home, ".codex/packages/standalone/current")
	os.Symlink(filepath.Join(home, ".codex/packages/standalone/releases/1.0"), current)
	s := Spec{Command: "codex", NativePaths: []string{".local/bin/codex"}, LinkFrom: []string{".codex/packages/standalone/current/bin/codex"}}

	if got := FindBinary(s, home); got == "" || managerOf(got, s, home) != "unknown" {
		t.Fatalf("before the link: %q, %s", got, managerOf(got, s, home))
	}
	if _, _, err := linkCommand(s, home); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, ".local/bin/codex")
	if m := managerOf(link, s, home); m != "unknown" {
		t.Fatalf("through the link: %s, want unknown", m)
	}
}

// Signing a CLI out from Settings drops a key saved for it, so the sign-out
// holds and Connect shows the key missing.
func TestSignOutDropsASavedKey(t *testing.T) {
	var forgot []string
	in := NewInventory(func() {}, nil)
	in.KeyDir = t.TempDir()
	tool := Tool{Kind: "claude", Name: "Claude", Spec: Spec{Command: "claude", APIKey: &APIKey{
		Name:   "ANTHROPIC_API_KEY",
		Forget: func(_ context.Context, k KeyUse) error { forgot = append(forgot, k.File); return nil },
	}}}
	file := filepath.Join(in.KeyDir, "claude.env")
	if err := in.dropSavedKey(context.Background(), tool); err != nil || len(forgot) != 0 {
		t.Fatalf("with no key: %v, forgot %v", err, forgot)
	}
	os.WriteFile(file, []byte("ANTHROPIC_API_KEY=sk\n"), 0o600)
	if err := in.dropSavedKey(context.Background(), tool); err != nil {
		t.Fatal(err)
	}
	if len(forgot) != 1 || forgot[0] != file {
		t.Fatalf("forgot %v", forgot)
	}
	if _, err := os.Stat(file); err == nil {
		t.Fatal("the key is still saved")
	}
}
