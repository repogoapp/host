//go:build unix

package clitool

import (
	"cmp"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/terminal"
)

// The user's terminal runs `claude` and `codex` by name, so every CLI the host
// finds is made reachable from ~/.local/bin, and that folder from the login
// shell. Nothing here replaces a file the user has, or changes which copy of
// a command they already run.

// localBin is ~/.local/bin, where installers and fetched builds link their
// CLIs, and which binfetch.OnPath puts on the host's own PATH.
func localBin(home string) string { return filepath.Join(home, ".local", "bin") }

// withoutDir is a PATH list without dir.
func withoutDir(path, dir string) string {
	return strings.Join(slices.DeleteFunc(filepath.SplitList(path), func(p string) bool { return p == dir }), string(os.PathListSeparator))
}

// FixCommands links each CLI found off PATH into ~/.local/bin, then, on
// Linux, puts that folder on the login shell's PATH. Run at start and after
// every install or update.
func (in *Inventory) FixCommands(ctx context.Context) {
	in.fixMu.Lock()
	defer in.fixMu.Unlock()
	home, err := os.UserHomeDir()
	if err != nil {
		return
	}
	for _, t := range in.Tools {
		if link, target, err := linkCommand(t.Spec, home); err != nil {
			in.log.Warn("clitool: link", "kind", t.Kind, "link", link, "err", err)
		} else if target != "" {
			in.log.Info("clitool: linked", "kind", t.Kind, "link", link, "target", target)
		}
	}
	if runtime.GOOS != "linux" {
		return
	}
	switch profile, err := ensureShellPath(ctx, home, terminal.LoginShell()); {
	case err != nil:
		in.log.Warn("clitool: shell path", "err", err)
	case profile != "":
		in.log.Info("clitool: added ~/.local/bin to the login shell's PATH", "profile", profile)
	}
}

// linkCommand links ~/.local/bin/<Command> to the CLI's own install when
// nothing on PATH runs that command and nothing is at the link: Codex's
// installer puts a daemon-only install under ~/.codex/packages with no link.
// The target is "" when there was nothing to do.
func linkCommand(s Spec, home string) (link, target string, err error) {
	if s.Command == "" {
		return "", "", nil
	}
	link = filepath.Join(localBin(home), s.Command)
	if _, err := os.Lstat(link); !errors.Is(err, fs.ErrNotExist) {
		return link, "", nil // the user's file or link, even a broken one, stays
	}
	if _, err := exec.LookPath(s.Command); err == nil {
		return link, "", nil
	}
	target = nativeBinary(home, append(slices.Clone(s.NativePaths), s.LinkFrom...))
	if target == "" {
		return link, "", nil
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		return link, "", err
	}
	// The path as found, a `current` link itself, so the command follows the
	// CLI's own updates.
	if err := os.Symlink(target, link); err != nil {
		return link, "", err
	}
	return link, target, nil
}

// pathMarker starts the block ensureShellPath adds, and finds it again.
const pathMarker = "# Added by RepoGo: the CLIs it installs live in ~/.local/bin"

// ensureShellPath adds ~/.local/bin to the profile the login shell reads when
// the terminal's login shell doesn't have it, as Debian's /etc/profile leaves
// root's PATH. It answers the profile it changed, "" when none needed it.
func ensureShellPath(ctx context.Context, home, shell string) (string, error) {
	bin := localBin(home)
	if st, err := os.Stat(bin); err != nil || !st.IsDir() {
		return "", nil // nothing installed there yet
	}
	profile := loginProfile(home, filepath.Base(shell), os.Getenv("ZDOTDIR"))
	if profile == "" {
		return "", nil // fish and others set PATH their own way
	}
	if old, err := os.ReadFile(profile); err == nil && strings.Contains(string(old), pathMarker) {
		return "", nil // added before; the user's later lines win
	}
	path, err := loginPath(ctx, shell, bin)
	if err != nil {
		return "", err
	}
	if slices.Contains(filepath.SplitList(path), bin) {
		return "", nil
	}
	f, err := os.OpenFile(profile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	defer f.Close()
	block := "\n" + pathMarker + "\n" +
		`case ":$PATH:" in *":$HOME/.local/bin:"*) ;; *) export PATH="$PATH:$HOME/.local/bin" ;; esac` + "\n"
	if _, err := f.WriteString(block); err != nil {
		return "", err
	}
	return profile, nil
}

// loginProfile is the file a login shell named name reads for the user: bash
// reads the first of .bash_profile, .bash_login and .profile; zsh .zprofile,
// in ZDOTDIR when that's set.
func loginProfile(home, name, zdotdir string) string {
	switch name {
	case "bash":
		for _, rel := range []string{".bash_profile", ".bash_login"} {
			if _, err := os.Stat(filepath.Join(home, rel)); err == nil {
				return filepath.Join(home, rel)
			}
		}
		return filepath.Join(home, ".profile")
	case "zsh":
		return filepath.Join(cmp.Or(zdotdir, home), ".zprofile")
	case "sh", "dash", "ash", "ksh":
		return filepath.Join(home, ".profile")
	}
	return ""
}

// loginMark brackets PATH in loginPath's output, apart from anything the
// user's profile prints.
const loginMark = "\x1frepogo-path\x1f"

// loginPath is PATH as a login shell sets it by itself: started with the
// host's environment minus bin, which the host added to its own PATH, so a
// shell that keeps the inherited PATH doesn't report bin as its own.
func loginPath(ctx context.Context, shell, bin string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "-l", "-c", `printf '\037repogo-path\037%s\037repogo-path\037' "$PATH"`)
	cmd.Env = append(terminal.Environ(nil), "PATH="+withoutDir(os.Getenv("PATH"), bin))
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	_, after, ok := strings.Cut(string(out), loginMark)
	path, _, closed := strings.Cut(after, loginMark)
	if !ok || !closed {
		return "", errors.New("the login shell printed no PATH")
	}
	return path, nil
}
