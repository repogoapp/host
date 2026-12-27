package screens

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Handset is a real iPhone, iPad or Android device this machine is paired with
// or connected to, or a running Android emulator, and what it says of its apps.
type Handset struct {
	// ID is an emulator's AVD name, as its screen's.
	ID       string
	Name     string
	Model    string // iPhone Air
	Platform Platform
	OS       OS
	Form     Form
	Status   PhoneStatus
	// UDID is what xcodebuild knows an iPhone by.
	UDID string
	Apps []PhoneApp // those installed; it only says when ready
}

// PhoneStatus is whether an app can be put on a phone now.
type PhoneStatus string

const (
	PhoneReady       PhoneStatus = "ready"
	PhoneUnreachable PhoneStatus = "unreachable"
	// PhoneDeveloperMode is an iPhone whose Developer Mode is off.
	PhoneDeveloperMode PhoneStatus = "developer_mode"
	// PhoneUnauthorized is an Android phone that hasn't allowed debugging from this machine.
	PhoneUnauthorized PhoneStatus = "unauthorized"
)

// PhoneApp is one app on a phone.
type PhoneApp struct {
	ID      string
	Version string // "1.1.2 (116)"
	// Configuration is debug or release, "" on an iPhone, which doesn't say.
	Configuration string
	// Install and Launch are marks that change with each install and each launch.
	Install, Launch string
	// InstalledAt and UsedAt are in ms, 0 when the phone doesn't say: an iPhone never does.
	InstalledAt, UsedAt int64
	// Opens is the phone's own count; -1 when it keeps none.
	Opens   int
	Running bool
}

// Phones asks every phone in reach about ids: iPhones paired with this Mac
// for development, reachable or not, and the Android phones adb is connected
// to. It takes a second or two.
func Phones(ctx context.Context, ids []string) []Handset {
	ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return !appName.MatchString(id) })
	if len(ids) == 0 {
		return nil
	}
	var apple, android []Handset
	var wg sync.WaitGroup
	if ios, _ := available(ctx); ios {
		wg.Go(func() { apple = applePhones(ctx, ids) })
	}
	if adb := androidTool("platform-tools", "adb"); adb != "" {
		wg.Go(func() { android = androidPhones(ctx, adb, ids, false) })
	}
	wg.Wait()
	return append(apple, android...)
}

// Emulators asks every running Android emulator about ids and whatever else
// was installed on it. One still starting is left out.
func Emulators(ctx context.Context, ids []string) []Handset {
	ids = slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return !appName.MatchString(id) })
	adb := androidTool("platform-tools", "adb")
	if adb == "" {
		return nil
	}
	return androidPhones(ctx, adb, ids, true)
}

// devicectl runs one of its commands and reads the result into out.
func devicectl(ctx context.Context, out any, args ...string) error {
	dir, err := os.MkdirTemp("", "repogo-devicectl")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	file := filepath.Join(dir, "out.json")
	if _, err := run(ctx, "xcrun", slices.Concat([]string{"devicectl"}, args, []string{"--timeout", "10", "--json-output", file})...); err != nil {
		return err
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, &struct {
		Result any `json:"result"`
	}{out})
}

func applePhones(ctx context.Context, ids []string) []Handset {
	var list struct {
		Devices []struct {
			Identifier       string
			DeviceProperties struct{ Name, OSVersionNumber, DeveloperModeStatus string }
			Hardware         struct{ Reality, Platform, MarketingName, UDID string } `json:"hardwareProperties"`
			Connection       struct{ PairingState string }                           `json:"connectionProperties"`
		}
	}
	if devicectl(ctx, &list, "list", "devices") != nil {
		return nil
	}
	found := make([]*Handset, len(list.Devices))
	var wg sync.WaitGroup
	for i, d := range list.Devices {
		if d.Hardware.Reality != "physical" || d.Connection.PairingState != "paired" ||
			(d.Hardware.Platform != "iOS" && d.Hardware.Platform != "iPadOS") {
			continue
		}
		wg.Go(func() {
			p := &Handset{ID: d.Identifier, UDID: d.Hardware.UDID, Name: d.DeviceProperties.Name, Model: d.Hardware.MarketingName, Platform: PlatformIOS,
				OS: OS{Name: "iOS", Version: d.DeviceProperties.OSVersionNumber}, Form: iosForm(d.Hardware.MarketingName), Status: PhoneUnreachable}
			if apps, ok := applePhoneApps(ctx, d.Identifier, ids); ok {
				p.Status, p.Apps = PhoneReady, apps
			}
			if d.DeviceProperties.DeveloperModeStatus == "disabled" {
				p.Status = PhoneDeveloperMode
			}
			found[i] = p
		})
	}
	wg.Wait()
	var out []Handset
	for _, p := range found {
		if p != nil {
			out = append(out, *p)
		}
	}
	return out
}

type appleApps struct {
	Apps []struct{ BundleIdentifier, Version, BundleVersion, URL string }
}

type appleProcesses struct {
	RunningProcesses []struct {
		Executable        string
		ProcessIdentifier int
	}
}

func applePhoneApps(ctx context.Context, device string, ids []string) ([]PhoneApp, bool) {
	var apps appleApps
	var processes appleProcesses
	var appsErr error
	var wg sync.WaitGroup
	wg.Go(func() { appsErr = devicectl(ctx, &apps, "device", "info", "apps", "--device", device) })
	wg.Go(func() { _ = devicectl(ctx, &processes, "device", "info", "processes", "--device", device) })
	wg.Wait()
	return parseApplePhone(apps, processes, ids), appsErr == nil
}

// parseApplePhone takes an app's folder as its install mark, since iOS makes
// a new one for each install, and its process as its launch mark.
func parseApplePhone(apps appleApps, processes appleProcesses, ids []string) []PhoneApp {
	var out []PhoneApp
	for _, a := range apps.Apps {
		if !slices.Contains(ids, a.BundleIdentifier) {
			continue
		}
		folder := strings.TrimSuffix(a.URL, "/")
		app := PhoneApp{ID: a.BundleIdentifier, Version: versionText(a.Version, a.BundleVersion), Install: folder, Opens: -1}
		for _, p := range processes.RunningProcesses {
			// The app's own process sits right in its folder; its extensions' are deeper.
			if name, ok := strings.CutPrefix(unescaped(p.Executable), unescaped(folder)+"/"); ok && !strings.Contains(name, "/") {
				app.Launch, app.Running = folder+"#"+strconv.Itoa(p.ProcessIdentifier), true
			}
		}
		out = append(out, app)
	}
	return out
}

func unescaped(u string) string {
	if s, err := url.PathUnescape(u); err == nil {
		return s
	}
	return u
}

func versionText(version, build string) string {
	if build == "" || build == version {
		return version
	}
	return version + " (" + build + ")"
}

// androidAsk is a device's name and traits, then a block for each app in $apps.
const androidAsk = `settings get global device_name; date +%z; getprop ro.product.model; getprop ro.build.version.release; getprop ro.build.characteristics
for p in $apps; do echo "@$p"
dumpsys package $p | grep -E 'versionName=|versionCode=|lastUpdateTime=|pkgFlags='
dumpsys usagestats $p | grep "package=$p .*appLaunchCount="
pidof $p >/dev/null && echo running
done; true`

func androidPhones(ctx context.Context, adb string, ids []string, emulators bool) []Handset {
	list, err := run(ctx, adb, "devices")
	if err != nil {
		return nil
	}
	serials, waiting := androidSerials(string(list))
	serials = slices.DeleteFunc(serials, func(s string) bool { return strings.HasPrefix(s, "emulator-") != emulators })
	// ids are checked against appName, so none can break out of the command.
	command := "getprop ro.serialno; apps='" + strings.Join(ids, " ") + "'\n" + androidAsk
	if emulators {
		waiting = nil
		command = `[ "$(getprop sys.boot_completed)" = 1 ] || exit 1; getprop ro.boot.qemu.avd_name; apps=$( (echo '` + strings.Join(ids, "\n") +
			"'; pm list packages -3 | cut -d: -f2) | sort -u)\n" + androidAsk
	}
	found := make([]Handset, len(serials))
	var wg sync.WaitGroup
	for i, serial := range serials {
		wg.Go(func() {
			if out, err := run(ctx, adb, "-s", serial, "shell", command); err == nil {
				found[i] = parseAndroidPhone(string(out))
			}
		})
	}
	wg.Wait()
	for _, serial := range waiting {
		found = append(found, Handset{ID: serial, Name: "Android phone", Platform: PlatformAndroid, OS: OS{Name: "Android"}, Form: FormPhone, Status: PhoneUnauthorized})
	}
	// One phone can be connected twice, by cable and over Wi-Fi.
	seen := map[string]bool{"": true}
	return slices.DeleteFunc(found, func(p Handset) bool {
		again := seen[p.ID]
		seen[p.ID] = true
		return again
	})
}

// androidSerials picks the online devices out of `adb devices`, and those
// waiting for their owner to allow debugging.
func androidSerials(out string) (online, waiting []string) {
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		switch {
		case len(fields) == 2 && fields[1] == "device":
			online = append(online, fields[0])
		case len(fields) == 2 && fields[1] == "unauthorized":
			waiting = append(waiting, fields[0])
		}
	}
	return online, waiting
}

var (
	androidVersion = regexp.MustCompile(`versionName=(\S+)`)
	androidBuild   = regexp.MustCompile(`versionCode=(\d+)`)
	androidUpdated = regexp.MustCompile(`lastUpdateTime=(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d)`)
	androidFlags   = regexp.MustCompile(`pkgFlags=\[([^\]]*)\]`)
	androidUsed    = regexp.MustCompile(`lastTimeUsed="(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d)"`)
	androidOpens   = regexp.MustCompile(`appLaunchCount=(\d+)`)
)

// parseAndroidPhone reads the reply to androidPhones' command: serial, name,
// time zone, model, version and traits, then a block for each app.
func parseAndroidPhone(out string) Handset {
	blocks := strings.Split(strings.ReplaceAll(out, "\r", ""), "\n@")
	head := strings.Split(blocks[0], "\n")
	if len(head) < 6 {
		return Handset{}
	}
	p := Handset{ID: strings.TrimSpace(head[0]), Name: strings.TrimSpace(head[1]), Model: strings.TrimSpace(head[3]), Platform: PlatformAndroid,
		OS: OS{Name: "Android", Version: strings.TrimSpace(head[4])}, Form: FormPhone, Status: PhoneReady}
	if strings.Contains(head[5], "tablet") {
		p.Form = FormTablet
	}
	if p.Name == "" || p.Name == "null" {
		p.Name = p.Model
	}
	at := func(clock string) int64 {
		t, err := time.Parse("2006-01-02 15:04:05 -0700", clock+" "+strings.TrimSpace(head[2]))
		if err != nil {
			return 0
		}
		return t.UnixMilli()
	}
	first := func(re *regexp.Regexp, s string) string {
		if m := re.FindStringSubmatch(s); m != nil {
			return m[1]
		}
		return ""
	}
	for _, block := range blocks[1:] {
		id, body, _ := strings.Cut(block, "\n")
		updated := first(androidUpdated, body)
		if updated == "" {
			continue // not installed
		}
		app := PhoneApp{ID: id, Version: versionText(first(androidVersion, body), first(androidBuild, body)),
			Install: updated, InstalledAt: at(updated), Running: strings.Contains("\n"+body+"\n", "\nrunning\n")}
		if flags := first(androidFlags, body); strings.Contains(flags, "DEBUGGABLE") {
			app.Configuration = "debug"
		} else if flags != "" {
			app.Configuration = "release"
		}
		// One line each for the day, week, month and year; the year's is the most.
		for _, m := range androidOpens.FindAllStringSubmatch(body, -1) {
			n, _ := strconv.Atoi(m[1])
			app.Opens = max(app.Opens, n)
		}
		for _, m := range androidUsed.FindAllStringSubmatch(body, -1) {
			app.UsedAt = max(app.UsedAt, at(m[1]))
		}
		p.Apps = append(p.Apps, app)
	}
	return p
}
