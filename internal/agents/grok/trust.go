package grok

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/apphome"
)

// Run for the phone, grok gates a repo's own MCP servers, hooks and rules on
// its folder trust only while xAI's feature flag for it is on, and asks no
// ACP client by default. So the host asks, keeps every Trust itself, and
// starts grok in a trusted folder with --trust so it loads them.

// trustFile is where the host keeps the folders trusted for Grok.
const trustFile = "grok-trust.json"

// trust is the folders trusted for Grok, saved in path; "" keeps none, so
// every turn asks. A Not now is kept by no one: the next turn asks again.
type trust struct {
	mu   sync.Mutex
	path string
}

// projectFiles is what grok reads from a workspace of its own that can run
// commands or change what it may do: MCP servers, hooks, LSP servers,
// plugins and permission rules.
var projectFiles = []string{".mcp.json", ".grok/config.toml", ".grok/hooks", ".grok/lsp.json", ".grok/plugins", ".claude/settings.json"}

// check runs before each turn in cwd. A folder trusted here goes ahead; any
// other is asked about. Trust saves it; Not now goes ahead only when the
// folder has none of grok's config, which it might otherwise load, and asks
// again on the next turn.
func (t *trust) check(ctx context.Context, cwd, chatID string, io agent.TurnIO) error {
	if cwd == "" || t.trusted(cwd) {
		return nil
	}
	key := agent.TrustKey(cwd)
	found := projectConfig(cwd)
	if agent.AskTrust(ctx, io, chatID, name, key, found) {
		if key == agent.HomeFolder() {
			return nil // never saved: it would cover every folder under home
		}
		if err := t.add(key); err != nil {
			return fmt.Errorf("save Grok's trust for %s: %w", filepath.Base(key), err)
		}
		return nil
	}
	if len(found) > 0 {
		return fmt.Errorf("%s runs %s's own .grok and MCP config, which can run commands, so it starts there only once you trust the folder", name, filepath.Base(key))
	}
	return nil
}

// trusted reports a folder trusted here, itself or through a folder above.
func (t *trust) trusted(cwd string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return agent.TrustedBy(t.load(), cwd)
}

// add saves key with the folders already saved, read again under the lock.
func (t *trust) add(key string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	saved := t.load()
	saved[key] = true
	if t.path == "" {
		return nil
	}
	return apphome.WriteJSON(t.path, slices.Sorted(maps.Keys(saved)), 0o600)
}

func (t *trust) load() map[string]bool {
	saved := map[string]bool{}
	if t.path == "" {
		return saved
	}
	var folders []string
	if _, err := apphome.ReadJSON(t.path, &folders); err != nil {
		return saved
	}
	for _, folder := range folders {
		saved[folder] = true
	}
	return saved
}

// projectConfig names the folder's own grok config, for the card: in the
// folder and at its repo's top.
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
		for _, rel := range projectFiles {
			if _, err := os.Stat(filepath.Join(d, rel)); err == nil {
				found = append(found, "Loads "+prefix+rel)
			}
		}
	}
	return found
}
