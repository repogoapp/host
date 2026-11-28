package codex

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/apphome"
)

// Codex ignores a repo's own .codex config until the folder is trusted, but
// run for the phone it never asks, so the host does, sharing the answer with
// the terminal through config.toml's [projects."<folder>"] trust_level.

// trustFolder asks to trust req.Cwd when Codex doesn't yet and no answer is
// kept, and reports a Trust saved to config.toml: the thread must reopen to
// read the folder's config. A no, or no one to ask, changes nothing, as
// Codex already leaves an untrusted folder's config alone.
func (r *runner) trustFolder(ctx context.Context, req agent.TurnRequest, io agent.TurnIO, sessionID string) bool {
	config := r.configFile()
	if req.Cwd == "" || trustedFolder(config, req.Cwd) {
		return false
	}
	key := agent.TrustKey(req.Cwd)
	if _, answered := r.trust.Get(key); answered || io.Ask == nil {
		return false
	}
	trusted := agent.AskTrust(ctx, io, sessionID, "Codex", key, projectConfig(req.Cwd))
	// Codex ignores a record for the home folder, as it would cover every
	// folder under it: that Trust, like every no, lasts until a restart.
	if !trusted || key == agent.HomeFolder() {
		r.trust.Set(key, trusted)
		return false
	}
	if err := markTrusted(config, key); err != nil {
		r.deps.Log.Warn("couldn't save Codex's trust for the folder", "cwd", req.Cwd, "err", err)
		r.trust.Set(key, true)
		return false
	}
	return true
}

func (r *runner) configFile() string { return filepath.Join(r.home, "config.toml") }

// projectConfig names what the folder's own Codex config would load, for the
// card: in the folder and at its repo's top.
func projectConfig(dir string) []string {
	dirs := []string{agent.ResolvedPath(dir)}
	if top, _ := agent.RepoTop(dir); top != "" && top != dirs[0] {
		dirs = append(dirs, top)
	}
	var found []string
	for _, d := range dirs {
		prefix := ""
		if d != dirs[0] {
			prefix = filepath.Base(d) + "/"
		}
		for _, name := range []string{"config.toml", "hooks.json"} {
			if _, err := os.Stat(filepath.Join(d, ".codex", name)); err == nil {
				found = append(found, "Loads "+prefix+".codex/"+name)
			}
		}
	}
	return found
}

// trustedFolder is whether config.toml trusts dir, as Codex looks it up.
// Only [projects."<folder>"] tables are read: Codex writes them that way.
func trustedFolder(configFile, dir string) bool {
	data, err := os.ReadFile(configFile)
	if err != nil {
		return false
	}
	saved := map[string]bool{}
	for folder, level := range projectLevels(data) {
		if level == "trusted" {
			saved[agent.ResolvedPath(folder)] = true
		}
	}
	return agent.TrustedBy(saved, dir)
}

// projectLevels is each [projects."<folder>"] table's trust_level.
func projectLevels(data []byte) map[string]string {
	levels := map[string]string{}
	folder := ""
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") {
			folder, _ = projectHeader(line)
			continue
		}
		if folder == "" {
			continue
		}
		if key, value, ok := strings.Cut(line, "="); ok && strings.TrimSpace(key) == "trust_level" {
			if level, err := strconv.Unquote(strings.TrimSpace(stripComment(value))); err == nil {
				levels[folder] = level
			}
		}
	}
	return levels
}

// projectHeader is the folder a [projects."<folder>"] header names.
func projectHeader(line string) (string, bool) {
	inner, ok := strings.CutPrefix(stripComment(line), "[projects.")
	if !ok || strings.HasPrefix(line, "[[") {
		return "", false
	}
	inner, ok = strings.CutSuffix(strings.TrimSpace(inner), "]")
	if !ok {
		return "", false
	}
	folder, err := strconv.Unquote(strings.TrimSpace(inner))
	if err != nil {
		return "", false
	}
	return folder, true
}

// stripComment drops a trailing # comment outside quotes.
func stripComment(s string) string {
	quoted := false
	for i, c := range s {
		switch {
		case c == '"' && (i == 0 || s[i-1] != '\\'):
			quoted = !quoted
		case c == '#' && !quoted:
			return strings.TrimSpace(s[:i])
		}
	}
	return strings.TrimSpace(s)
}

// markTrusted sets trust_level = "trusted" for dir: in its table when one
// exists, else in a table added at the end. Every other line stays as it
// was, and the file is replaced in one rename, through a symlink to it.
func markTrusted(configFile, dir string) error {
	if real, err := filepath.EvalSymlinks(configFile); err == nil {
		configFile = real
	}
	mode := os.FileMode(0o600)
	data, err := os.ReadFile(configFile)
	switch {
	case err == nil:
		if info, err := os.Stat(configFile); err == nil {
			mode = info.Mode().Perm()
		}
	case errors.Is(err, fs.ErrNotExist):
	default:
		return err
	}
	dir = filepath.Clean(dir)
	trust := `trust_level = "trusted"`
	lines := strings.Split(string(data), "\n")
	for i, line := range lines {
		if folder, ok := projectHeader(strings.TrimSpace(line)); !ok || folder != dir {
			continue
		}
		// The table's own lines run to the next header.
		end := i + 1
		for end < len(lines) && !strings.HasPrefix(strings.TrimSpace(lines[end]), "[") {
			if key, _, ok := strings.Cut(lines[end], "="); ok && strings.TrimSpace(key) == "trust_level" {
				lines[end] = trust
				return apphome.WriteFile(configFile, []byte(strings.Join(lines, "\n")), mode)
			}
			end++
		}
		lines = append(lines[:i+1], append([]string{trust}, lines[i+1:]...)...)
		return apphome.WriteFile(configFile, []byte(strings.Join(lines, "\n")), mode)
	}
	var out bytes.Buffer
	out.Write(data)
	if len(data) > 0 && !bytes.HasSuffix(data, []byte("\n")) {
		out.WriteByte('\n')
	}
	if len(data) > 0 {
		out.WriteByte('\n')
	}
	out.WriteString("[projects." + strconv.Quote(dir) + "]\n" + trust + "\n")
	return apphome.WriteFile(configFile, out.Bytes(), mode)
}
