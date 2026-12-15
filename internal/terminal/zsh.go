package terminal

import (
	"os"
	"path/filepath"
)

// A zsh on a RepoGo console starts from files the host writes (ZDOTDIR). Each
// runs the user's own file of that name, never changing it; the last hands
// ZDOTDIR back and shortens the prompt to the folder, for a phone's screen.
// Powerlevel10k, which redraws its own, is left alone, and so is any prompt
// when the user's files set REPOGO_KEEP_PROMPT.

// zshFiles are the startup files, by name. _repogo_dir holds the host's
// folder while the user's file runs with their own ZDOTDIR, since zsh finds
// the next file in ZDOTDIR.
var zshFiles = map[string]string{
	".zshenv": zshHeader + `_repogo_dir=$ZDOTDIR
if [[ -n $REPOGO_USER_ZDOTDIR ]]; then ZDOTDIR=$REPOGO_USER_ZDOTDIR; else unset ZDOTDIR; fi
[[ -r ${ZDOTDIR:-$HOME}/.zshenv ]] && source ${ZDOTDIR:-$HOME}/.zshenv
# Their .zshenv may move ZDOTDIR; the rest of their files are there.
REPOGO_USER_ZDOTDIR=$ZDOTDIR
ZDOTDIR=$_repogo_dir
unset _repogo_dir
`,
	".zprofile": zshHeader + zshRun(".zprofile"),
	// macOS's /etc/zshrc has just put the history in ZDOTDIR, which is
	// still this folder; it goes back beside the user's files.
	".zshrc": zshHeader + `[[ $HISTFILE == $ZDOTDIR/* ]] && HISTFILE=${REPOGO_USER_ZDOTDIR:-$HOME}/${HISTFILE:t}
` + zshRun(".zshrc"),
	".zlogin": zshHeader + `if [[ -n $REPOGO_USER_ZDOTDIR ]]; then export ZDOTDIR=$REPOGO_USER_ZDOTDIR; else unset ZDOTDIR; fi
unset REPOGO_USER_ZDOTDIR
[[ -r ${ZDOTDIR:-$HOME}/.zlogin ]] && source ${ZDOTDIR:-$HOME}/.zlogin
if [[ -o interactive && -z $REPOGO_KEEP_PROMPT ]] && (( ! ${+functions[p10k]} )); then
  PROMPT='%1~ %# '
fi
`,
}

const zshHeader = "# Written by RepoGo for its terminals; rewritten each time the host starts.\n"

// zshRun runs the user's own copy of name with their ZDOTDIR.
func zshRun(name string) string {
	return `_repogo_dir=$ZDOTDIR
if [[ -n $REPOGO_USER_ZDOTDIR ]]; then ZDOTDIR=$REPOGO_USER_ZDOTDIR; else unset ZDOTDIR; fi
[[ -r ${ZDOTDIR:-$HOME}/` + name + ` ]] && source ${ZDOTDIR:-$HOME}/` + name + `
ZDOTDIR=$_repogo_dir
unset _repogo_dir
`
}

// writeZshFiles writes the startup files into dir.
func writeZshFiles(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for name, body := range zshFiles {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// shellEnv is what a console's shell gets on top of ptyEnv: for zsh, the
// startup files above, written the first time; nothing for other shells or
// when the files can't be written.
func (m *Manager) shellEnv(shell string) []string {
	if m.ShellDir == "" || filepath.Base(shell) != "zsh" {
		return nil
	}
	dir := filepath.Join(m.ShellDir, "zsh")
	m.zshOnce.Do(func() {
		if err := writeZshFiles(dir); err != nil {
			m.zshErr = err
			m.log.Warn("terminal: zsh startup files not written; shells keep their own prompt", "err", err)
		}
	})
	if m.zshErr != nil {
		return nil
	}
	return []string{"REPOGO_USER_ZDOTDIR=" + os.Getenv("ZDOTDIR"), "ZDOTDIR=" + dir}
}
