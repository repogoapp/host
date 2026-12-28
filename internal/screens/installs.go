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

// Install is an app on a simulator, and when it went there.
type Install struct {
	Screen   Screen
	BundleID string
	// App is the bundle's name without .app, as the build named it.
	App string
	// InstalledAt is when the app was last installed, in ms.
	InstalledAt int64
	// BuiltAt is when its binary was written, in ms, 0 when unknown. Installing keeps it.
	BuiltAt int64
	// LaunchedAt is when the app was opened, in ms, 0 once it no longer runs.
	LaunchedAt int64
	// Configuration is how it was built, in lower case: debug, release or the
	// project's own name for it. "" when the build doesn't say.
	Configuration string
}

// SimApp is an app someone installed on a simulator, as it shows there.
type SimApp struct {
	Install
	// Name is the one under its icon, and Icon its icon's file, "" for none.
	Name, Icon string
}

// SimApps is every app installed on this machine's iOS simulators, newest
// install first. It reads the simulators' folders, so a simulator that is
// shut down answers too.
func SimApps(ctx context.Context) ([]SimApp, error) {
	sims, err := simulators.list(ctx)
	if err != nil {
		return nil, err
	}
	out := []SimApp{}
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
			bundle := simulators.bundle(ctx, app)
			container, err := os.Stat(filepath.Dir(app))
			if err != nil || bundle.id == "" {
				continue
			}
			configuration, built := simulators.binary(app)
			out = append(out, SimApp{Install{Screen: sim, BundleID: bundle.id, App: strings.TrimSuffix(filepath.Base(app), ".app"),
				InstalledAt: container.ModTime().UnixMilli(), BuiltAt: built, LaunchedAt: launched[app], Configuration: configuration},
				bundle.name, bundle.icon})
		}
	}
	slices.SortStableFunc(out, func(a, b SimApp) int { return cmp.Compare(b.InstalledAt, a.InstalledAt) })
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

	bundles sync.Map // an app's path to its simBundle
	// built is each app's configuration, by path and install time.
	built sync.Map
}

type simBundle struct {
	mtime          time.Time
	id, name, icon string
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
	devices := filepath.Join(home, "Library/Developer/CoreSimulator/Devices")
	for _, path := range []string{
		// The folder changes with a simulator made or deleted; the plist follows later.
		devices, filepath.Join(devices, "device_set.plist"),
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
	sortDevices(out)
	return out, true
}

// bundle is what an installed app's Info.plist says, empty when it can't be read.
func (c *simCache) bundle(ctx context.Context, app string) simBundle {
	plist := filepath.Join(app, "Info.plist")
	info, err := os.Stat(plist)
	if err != nil {
		return simBundle{}
	}
	if v, ok := c.bundles.Load(app); ok && v.(simBundle).mtime.Equal(info.ModTime()) {
		return v.(simBundle)
	}
	value := func(key string) string {
		raw, err := run(ctx, "plutil", "-extract", key, "raw", "-o", "-", plist)
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(raw))
	}
	b := simBundle{mtime: info.ModTime(), id: value("CFBundleIdentifier")}
	if b.id == "" {
		return simBundle{}
	}
	b.name = cmp.Or(value("CFBundleDisplayName"), value("CFBundleName"), strings.TrimSuffix(filepath.Base(app), ".app"))
	for _, size := range []string{"60x60@3x", "60x60@2x", "76x76@2x~ipad"} {
		if icons, _ := filepath.Glob(filepath.Join(app, "*"+size+".png")); len(icons) > 0 {
			b.icon = icons[0]
			break
		}
	}
	c.bundles.Store(app, b)
	return b
}

// simProducts is the folder Xcode built a simulator app in, which the linker
// leaves in the app's binary with the paths of what it linked.
var simProducts = regexp.MustCompile(`/([A-Za-z0-9 _.]{1,40})-(?:iphone|watch)simulator/`)

// binary is how an installed app was built, "" when its binary doesn't say,
// and when, in ms. Xcode signs the binary again on every build that changes the app.
func (c *simCache) binary(app string) (configuration string, builtAt int64) {
	binary := filepath.Join(app, strings.TrimSuffix(filepath.Base(app), ".app"))
	info, err := os.Stat(binary)
	if err != nil {
		return "", 0
	}
	builtAt = info.ModTime().UnixMilli()
	key := binary + info.ModTime().String()
	if v, ok := c.built.Load(key); ok {
		return v.(string), builtAt
	}
	f, err := os.Open(binary)
	if err != nil {
		return "", builtAt
	}
	defer f.Close()
	configuration = strings.ToLower(lastMatch(f, info.Size(), simProducts))
	c.built.Store(key, configuration)
	return configuration, builtAt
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
