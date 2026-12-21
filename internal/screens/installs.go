package screens

import (
	"bytes"
	"cmp"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// Install is one of a project's apps on a simulator, and when it went there.
type Install struct {
	Screen   Screen `json:"screen"`
	BundleID string `json:"bundle_id"`
	// App is the bundle's name without .app, as the build named it.
	App string `json:"app"`
	// InstalledAt is when the app was last installed, in ms.
	InstalledAt int64 `json:"installed_at"`
}

// Installs is every app on this machine's iOS simulators whose bundle ID is
// one of ids, newest install first. It reads the simulators' folders, so a
// simulator that is shut down answers too.
func Installs(ctx context.Context, ids []string) ([]Install, error) {
	if len(ids) == 0 {
		return []Install{}, nil
	}
	sims, err := ListIOS(ctx)
	if err != nil {
		return nil, err
	}
	out := []Install{}
	for _, sim := range sims {
		out = append(out, simInstalls(ctx, sim, ids)...)
	}
	slices.SortStableFunc(out, func(a, b Install) int { return cmp.Compare(b.InstalledAt, a.InstalledAt) })
	return out, nil
}

// simInstalls reads one simulator's app containers. An Info.plist that never
// mentions one of ids is passed over unparsed, so plutil runs only for likely
// matches.
func simInstalls(ctx context.Context, sim Screen, ids []string) []Install {
	if sim.data == "" {
		return nil
	}
	root := filepath.Join(sim.data, "Containers", "Bundle", "Application")
	containers, _ := os.ReadDir(root)
	var out []Install
	for _, c := range containers {
		apps, _ := filepath.Glob(filepath.Join(root, c.Name(), "*.app"))
		for _, app := range apps {
			plist := filepath.Join(app, "Info.plist")
			data, err := os.ReadFile(plist)
			if err != nil || !slices.ContainsFunc(ids, func(id string) bool { return bytes.Contains(data, []byte(id)) }) {
				continue
			}
			raw, err := run(ctx, "plutil", "-extract", "CFBundleIdentifier", "raw", "-o", "-", plist)
			id := strings.TrimSpace(string(raw))
			if err != nil || !slices.Contains(ids, id) {
				continue
			}
			info, err := c.Info()
			if err != nil {
				continue
			}
			out = append(out, Install{Screen: sim, BundleID: id, App: strings.TrimSuffix(filepath.Base(app), ".app"),
				InstalledAt: info.ModTime().UnixMilli()})
		}
	}
	return out
}
