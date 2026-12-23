package power

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"runtime"
)

// sudoersInstall writes the rule ($2) into a root-owned file, checks it with
// visudo and installs it at $1, all as root: a user-owned temp file between
// the check and the install could be swapped for another rule.
const sudoersInstall = `set -e; f=$(mktemp /tmp/repogo-sudoers.XXXXXX); trap 'rm -f "$f"' EXIT
printf '%s' "$2" > "$f"; /usr/sbin/visudo -cf "$f"; /usr/bin/install -m 0440 -o root -g wheel "$f" "$1"`

// sudoersRemove removes the rule at $1, which stops a running host from
// setting SleepDisabled again, then clears it when $2 says the host set it.
const sudoersRemove = `set -e; /bin/rm -f "$1"
if [ "$2" = held ]; then ` + pmset + ` -a disablesleep 0; fi`

var errMacOnly = errors.New("the lid hold is macOS only")

// Enabled reports whether the sudoers rule is installed.
func Enabled() bool {
	_, err := os.Stat(SudoersPath)
	return err == nil
}

// AsRoot runs a shell script as root, its args as $1 and on, once the user
// gives their password: Terminal or Dialog.
type AsRoot func(ctx context.Context, script string, args ...string) error

// Enable installs the sudoers rule, asking for the user's password once.
func Enable(ctx context.Context, root AsRoot) error {
	if runtime.GOOS != "darwin" {
		return errMacOnly
	}
	u, err := user.Current()
	if err != nil {
		return err
	}
	rule, err := SudoersRule(u.Username)
	if err != nil {
		return err
	}
	if err := root(ctx, sudoersInstall, SudoersPath, rule); err != nil {
		return fmt.Errorf("installing the sudoers rule: %w", err)
	}
	return nil
}

// Disable removes the rule and clears a SleepDisabled the host set.
func Disable(ctx context.Context, root AsRoot) error {
	if runtime.GOOS != "darwin" {
		return errMacOnly
	}
	marker, err := markerPath()
	if err != nil {
		return err
	}
	held := ""
	if _, err := os.Stat(marker); err == nil {
		held = "held"
	}
	if err := root(ctx, sudoersRemove, SudoersPath, held); err != nil {
		return fmt.Errorf("removing the sudoers rule: %w", err)
	}
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Status describes the lid hold for `repogo keep-awake status`.
func Status(ctx context.Context) (string, error) {
	if runtime.GOOS != "darwin" {
		return "", errMacOnly
	}
	rule := "off (run repogo keep-awake enable)"
	if Enabled() {
		rule = "enabled (" + SudoersPath + ")"
	}
	out, err := output(ctx, pmset, "-g")
	if err != nil {
		return "", err
	}
	flag := "0"
	if parseSleepDisabled(out) {
		flag = "1, set outside RepoGo"
		if marker, err := markerPath(); err == nil {
			if _, err := os.Stat(marker); err == nil {
				flag = "1, held by the host"
			}
		}
	}
	return fmt.Sprintf("Lid hold: %s\nSleepDisabled: %s\nIdle sleep is held while the host runs with a paired device.", rule, flag), nil
}

// Terminal asks for the password at the terminal, through sudo.
func Terminal(ctx context.Context, script string, args ...string) error {
	cmd := exec.CommandContext(ctx, "/usr/bin/sudo", append([]string{"/bin/sh", "-c", script, "sh"}, args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
