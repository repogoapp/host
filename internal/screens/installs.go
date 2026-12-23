package screens

import (
	"cmp"
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Install is one of a project's apps on a simulator, and when it went there.
type Install struct {
	Screen   Screen `json:"screen"`
	BundleID string `json:"bundle_id"`
	// App is the bundle's name without .app, as the build named it.
	App string `json:"app"`
	// InstalledAt is when the app was last installed, in ms.
	InstalledAt int64 `json:"installed_at"`
	// LaunchedAt is when the app was opened, in ms, while it still runs.
	LaunchedAt int64 `json:"launched_at,omitempty"`
	// Configuration is how it was built, in lower case: debug, release or the
	// project's own name for it. Absent when the build doesn't say.
	Configuration string `json:"configuration,omitempty"`
	// Builds is how many installs the host has seen here, the first it found
	// included, and Opens how many launches it noticed. The host's hints fill them.
	Builds int `json:"builds,omitempty"`
	Opens  int `json:"opens,omitempty"`
}

// Installs is every app on this machine's iOS simulators whose bundle ID is
// one of ids, newest install first. It reads the simulators' folders, so a
// simulator that is shut down answers too.
func Installs(ctx context.Context, ids []string) ([]Install, error) {
	if len(ids) == 0 {
		return []Install{}, nil
	}
	sims, err := simulators.list(ctx)
	if err != nil {
		return nil, err
	}
	out := []Install{}
	var launched map[string]int64
	if slices.ContainsFunc(sims, Screen.Booted) {
		launched = launches()
	}
	for _, sim := range sims {
		if sim.data == "" {
			continue
		}
		apps, _ := filepath.Glob(filepath.Join(sim.data, "Containers", "Bundle", "Application", "*", "*.app"))
		for _, app := range apps {
			id := simulators.bundleID(ctx, app)
			container, err := os.Stat(filepath.Dir(app))
			if err != nil || !slices.Contains(ids, id) {
				continue
			}
			out = append(out, Install{Screen: sim, BundleID: id, App: strings.TrimSuffix(filepath.Base(app), ".app"),
				InstalledAt: container.ModTime().UnixMilli(), LaunchedAt: launched[app], Configuration: simulators.configuration(app)})
		}
	}
	slices.SortStableFunc(out, func(a, b Install) int { return cmp.Compare(b.InstalledAt, a.InstalledAt) })
	return out, nil
}

// Simulator is this machine's iOS simulator with that id, from what's kept of
// them; false when there's none.
func Simulator(ctx context.Context, id string) (Screen, bool) {
	sims, err := simulators.list(ctx)
	if i := slices.IndexFunc(sims, func(s Screen) bool { return s.ID == id }); err == nil && i >= 0 {
		return sims[i], true
	}
	return Screen{}, false
}

// simulators keeps what simctl and plutil answered, each slow to start, until
// the files behind the answer change.
var simulators simCache

type simCache struct {
	mu    sync.Mutex
	stamp string
	sims  []Screen

	ids sync.Map // an app's path to its simBundle
	// built is each app's configuration, by path and install time.
	built sync.Map
}

type simBundle struct {
	mtime time.Time
	id    string
}

var (
	simName  = regexp.MustCompile(`<key>name</key>\s*<string>([^<&]+)</string>`)
	simPhase = regexp.MustCompile(`<key>state</key>\s*<integer>(\d)</integer>`)
	// simPhases is CoreSimulator's state numbers.
	simPhases = map[string]ScreenState{"1": StateShutdown, "2": StateBooting, "3": StateBooted, "4": StateShuttingDown}
)

// list is ListIOS, asked again only when a simulator or an iOS version is
// added or removed. Each one's name and state are read from its own
// device.plist; one that doesn't read as expected asks simctl.
func (c *simCache) list(ctx context.Context) ([]Screen, error) {
	home, _ := os.UserHomeDir()
	stamp := ""
	for _, path := range []string{
		filepath.Join(home, "Library/Developer/CoreSimulator/Devices/device_set.plist"),
		"/Library/Developer/CoreSimulator/Images/images.plist",
	} {
		if info, err := os.Stat(path); err == nil {
			stamp += info.ModTime().String() + "|"
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if stamp != "" && stamp == c.stamp {
		if sims, ok := refreshed(c.sims); ok {
			return sims, nil
		}
	}
	sims, err := ListIOS(ctx)
	if err != nil {
		return nil, err
	}
	c.stamp, c.sims = stamp, sims
	return slices.Clone(sims), nil
}

// refreshed is sims with each one's name and state as its device.plist has them now.
func refreshed(sims []Screen) ([]Screen, bool) {
	out := slices.Clone(sims)
	for i := range out {
		data, err := os.ReadFile(filepath.Join(filepath.Dir(out[i].data), "device.plist"))
		if err != nil {
			return nil, false
		}
		name, phase := simName.FindSubmatch(data), simPhase.FindSubmatch(data)
		if name == nil || phase == nil || simPhases[string(phase[1])] == "" {
			return nil, false
		}
		out[i].Name, out[i].State = string(name[1]), simPhases[string(phase[1])]
	}
	return out, true
}

// bundleID is an installed app's, "" when its Info.plist can't be read.
func (c *simCache) bundleID(ctx context.Context, app string) string {
	plist := filepath.Join(app, "Info.plist")
	info, err := os.Stat(plist)
	if err != nil {
		return ""
	}
	if v, ok := c.ids.Load(app); ok && v.(simBundle).mtime.Equal(info.ModTime()) {
		return v.(simBundle).id
	}
	raw, err := run(ctx, "plutil", "-extract", "CFBundleIdentifier", "raw", "-o", "-", plist)
	if err != nil {
		return ""
	}
	id := strings.TrimSpace(string(raw))
	c.ids.Store(app, simBundle{info.ModTime(), id})
	return id
}

// simProducts is the folder Xcode built a simulator app in, which the linker
// leaves in the app's binary with the paths of what it linked.
var simProducts = regexp.MustCompile(`/([A-Za-z0-9 _.]{1,40})-iphonesimulator/`)

// configuration is how an installed app was built, "" when its binary doesn't say.
func (c *simCache) configuration(app string) string {
	binary := filepath.Join(app, strings.TrimSuffix(filepath.Base(app), ".app"))
	info, err := os.Stat(binary)
	if err != nil {
		return ""
	}
	key := binary + info.ModTime().String()
	if v, ok := c.built.Load(key); ok {
		return v.(string)
	}
	f, err := os.Open(binary)
	if err != nil {
		return ""
	}
	defer f.Close()
	name := lastMatch(f, info.Size(), simProducts)
	c.built.Store(key, strings.ToLower(name))
	return strings.ToLower(name)
}

// lastMatch is re's first group in the last block of f that has a match. It
// reads from the end, where a binary keeps its paths: one can be 100 MB.
func lastMatch(f io.ReaderAt, size int64, re *regexp.Regexp) string {
	const block, overlap = 1 << 20, 128
	buf := make([]byte, block+overlap)
	for start := size - block; ; start -= block {
		from := max(start, 0)
		n, _ := f.ReadAt(buf[:min(start+block+overlap, size)-from], from)
		if m := re.FindSubmatch(buf[:n]); m != nil {
			return string(m[1])
		}
		if start <= 0 {
			return ""
		}
	}
}
