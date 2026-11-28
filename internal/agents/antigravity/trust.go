package antigravity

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

// Run for the phone (agy acp, agy -p), Antigravity loads a repo's own
// .agents hooks and MCP servers whether or not the folder is trusted, and
// keeps its own trust where the host can't read it. So the host asks, and
// keeps every Trust itself, in its state folder.

// trustFile is where the host keeps the folders trusted for Antigravity.
const trustFile = "antigravity-trust.json"

// trust is the folders trusted for Antigravity, saved in path; "" keeps
// none, so every turn asks. A Not now is kept by no one: the next turn asks
// again.
type trust struct {
	mu   sync.Mutex
	path string
}

// configDirs is where agy reads a workspace's own customizations.
var configDirs = []string{".agents", ".agent", "_agents", "_agent"}

// check runs before each turn in cwd. A folder trusted here goes ahead; any
// other is asked about. Trust saves it; Not now goes ahead only when the
// folder has no Antigravity config of its own, which it would otherwise
// load, and asks again on the next turn.
func (t *trust) check(ctx context.Context, cwd, chatID string, io agent.TurnIO) error {
	if cwd == "" {
		return nil
	}
	if agent.TrustedBy(t.saved(), cwd) {
		return nil
	}
	key := agent.TrustKey(cwd)
	found := projectConfig(cwd)
	if agent.AskTrust(ctx, io, chatID, name, key, found) {
		if key == agent.HomeFolder() {
			return nil // never saved: it would cover every folder under home
		}
		if err := t.add(key); err != nil {
			return fmt.Errorf("save Antigravity's trust for %s: %w", filepath.Base(key), err)
		}
		return nil
	}
	if len(found) > 0 {
		return fmt.Errorf("%s runs %s's own .agents config, which can run commands, so it starts there only once you trust the folder", name, filepath.Base(key))
	}
	return nil
}

func (t *trust) saved() map[string]bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.load()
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

// projectConfig names the folder's own Antigravity config, for the card:
// in the folder and at its repo's top.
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
		for _, sub := range configDirs {
			if entries, err := os.ReadDir(filepath.Join(d, sub)); err == nil && len(entries) > 0 {
				for _, e := range entries {
					found = append(found, "Loads "+prefix+sub+"/"+e.Name())
				}
			}
		}
	}
	return found
}
