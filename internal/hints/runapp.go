package hints

import (
	"cmp"
	"context"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/actions"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/project"
	"github.com/repogoapp/host/internal/screens"
	"github.com/repogoapp/host/internal/store"
)

var (
	ErrUnknownApp  = errkind.New(errkind.NotFound, "hints: the project has no app with that id")
	ErrCannotBuild = errkind.New(errkind.Invalid, "hints: the project has no Xcode scheme or Gradle wrapper that builds that app that way")
)

// failedFor is how long a first run that failed is still listed.
const failedFor = time.Hour

// AppRun is an app on a simulator or phone that RunApp can build and open.
type AppRun struct {
	// ScreenID is the simulator's, or the phone's in phones.
	ScreenID string `json:"screen_id"`
	AppID    string `json:"app_id"`
	// Last is RunApp's newest run of it, absent before the first.
	Last *actions.Run `json:"last,omitempty"`
	// Screen is set when it's a simulator the app isn't on yet, so no sim lists it.
	Screen *screens.Screen `json:"screen,omitempty"`
}

// runOn is the iOS and Android platforms that the project says how to build app for.
func runOn(builds project.Builds, app project.App) []Target {
	var out []Target
	for _, p := range []screens.Platform{screens.PlatformIOS, screens.PlatformAndroid} {
		if !slices.Contains(app.Platforms, string(p)) {
			continue
		}
		for _, id := range app.IDs {
			if _, ok := script(builds, screens.Install{Screen: screens.Screen{Platform: p}, BundleID: id}, nil, ""); ok {
				configurations := []string{"Debug", "Release"} // every Android module has these
				if p == screens.PlatformIOS {
					configurations = builds.Configurations(id)
				}
				out = append(out, Target{p, id, configurations})
				break
			}
		}
	}
	return out
}

// appRuns is the sims' apps that can be run again, in their order, then the
// phones', then the runs of apps on devices that don't have them.
func (s *Service) appRuns(ctx context.Context, dir string, builds project.Builds, apps []App, sims []screens.Install) ([]AppRun, error) {
	last, err := s.d.Actions.LastRuns(dir)
	var out []AppRun
	add := func(in screens.Install, phone *screens.Handset) {
		run, ran := last[runName(in.Screen.ID, in.BundleID)]
		delete(last, runName(in.Screen.ID, in.BundleID))
		if _, ok := script(builds, in, phone, in.Configuration); !ok {
			return
		}
		r := AppRun{ScreenID: in.Screen.ID, AppID: in.BundleID}
		if ran {
			r.Last = &run
		}
		out = append(out, r)
	}
	for _, in := range sims {
		add(in, nil)
	}
	for _, a := range apps {
		for _, d := range a.Devices {
			if phone := s.phone(d.ID); phone != nil {
				add(onPhone(*phone, d.AppID, d.Configuration), phone)
			}
		}
	}
	var first []AppRun
	for name, run := range last {
		failed := run.Status == store.RunExited && (run.ExitCode == nil || *run.ExitCode != 0) &&
			time.Since(time.UnixMilli(run.EndedAt)) < failedFor
		id, screenID, ok := parseRunName(name)
		if !ok || run.Status != store.RunRunning && !failed {
			continue
		}
		for _, a := range apps {
			i := slices.IndexFunc(a.RunOn, func(t Target) bool { return t.AppID == id })
			if i < 0 {
				continue
			}
			if s.phone(screenID) != nil {
				first = append(first, AppRun{ScreenID: screenID, AppID: id, Last: &run})
			} else if screen, ok := s.screen(ctx, screenID); ok {
				first = append(first, AppRun{ScreenID: screenID, AppID: id, Last: &run, Screen: &screen})
			}
			break
		}
	}
	slices.SortFunc(first, func(a, b AppRun) int { return cmp.Compare(b.Last.StartedAt, a.Last.StartedAt) })
	return append(out, first...), err
}

// screen is the simulator or emulator with that id.
func (s *Service) screen(ctx context.Context, id string) (screens.Screen, bool) {
	if screen, ok := s.d.Simulator(ctx, id); ok {
		return screen, true
	}
	return screens.Emulator(id)
}

// onPhone is an app on a phone as script takes it.
func onPhone(p screens.Handset, appID, configuration string) screens.Install {
	return screens.Install{Screen: screens.Screen{ID: p.ID, Name: p.Name, Platform: p.Platform}, BundleID: appID, Configuration: configuration}
}

// RunApp builds the app, installs it on that simulator, starting one that's
// off, or that phone, and opens it, as one of the project's action runs. An empty
// configuration is the installed build's, else the project's own default. One
// already going is answered.
func (s *Service) RunApp(ctx context.Context, caller device.ID, path, screenID, appID, configuration string) (actions.Run, error) {
	dir, err := s.d.Paths.Contain(path)
	if err != nil {
		return actions.Run{}, err
	}
	apps := s.d.Apps(dir)
	a := slices.IndexFunc(apps, func(a project.App) bool { return slices.Contains(a.IDs, appID) })
	if a < 0 {
		return actions.Run{}, ErrUnknownApp
	}
	var in screens.Install
	here := func(in screens.Install) bool { return in.Screen.ID == screenID && in.BundleID == appID }
	phone := s.phone(screenID)
	if phone != nil {
		rows, err := s.d.Store.AppDevices(store.OnPhone, []string{appID})
		if err != nil {
			return actions.Run{}, err
		}
		in = onPhone(*phone, appID, "")
		if i := slices.IndexFunc(rows, func(r store.AppDevice) bool { return r.DeviceID == screenID }); i >= 0 {
			in.Configuration = rows[i].Configuration
		}
	} else if sims := s.installs(ctx, apps); slices.ContainsFunc(sims, here) {
		in = sims[slices.IndexFunc(sims, here)]
	} else if screen, ok := s.screen(ctx, screenID); ok {
		in = screens.Install{Screen: screen, BundleID: appID}
	} else {
		return actions.Run{}, screens.ErrUnknown
	}
	if configuration == "" {
		configuration = in.Configuration
	}
	cmd, ok := script(s.d.Builds(dir), in, phone, configuration)
	if !ok {
		return actions.Run{}, ErrCannotBuild
	}
	run, err := s.d.Actions.StartCommand(caller, dir, runName(screenID, appID), cmd)
	if err == nil && phone == nil {
		// It boots during the build. An emulator is the host's to start, not the
		// run's, so stopping the run leaves it on.
		go func() {
			if err := s.d.Boot(context.WithoutCancel(ctx), screenID); err != nil {
				s.d.Log.Warn("hints: simulator not started", "screen", screenID, "err", err)
			}
		}()
	}
	return run, err
}

// script is the command that runs in again, on phone when it's on one, false
// when the project doesn't say how to build it.
func script(builds project.Builds, in screens.Install, phone *screens.Handset, configuration string) (string, bool) {
	if in.Screen.Platform == screens.PlatformAndroid {
		how, ok := builds.Gradle(in.BundleID)
		if !ok || runtime.GOOS == "windows" {
			return "", false
		}
		if in.App == "" {
			in.App = how.Name
		}
		return androidScript(how, in, phone != nil, configuration), true
	}
	how, ok := builds.Xcode(in.BundleID, in.App, configuration)
	if !ok || runtime.GOOS != "darwin" {
		return "", false
	}
	if phone != nil {
		return iphoneScript(how, *phone, in.BundleID), true
	}
	return simScript(how, in.Screen, in.BundleID), true
}

// runName is what an app's runs on a simulator or phone are kept under.
func runName(screenID, appID string) string { return "run_app " + appID + " " + screenID }

func parseRunName(name string) (appID, screenID string, ok bool) {
	rest, ok := strings.CutPrefix(name, "run_app ")
	appID, screenID, found := strings.Cut(rest, " ")
	return appID, screenID, ok && found
}

// xcodeBuild builds for the device xcodebuild knows by that id, leaving the
// app's path in $app and its id in $id. It builds where Xcode does, so what
// Xcode already built is reused.
func xcodeBuild(how project.XcodeRun, device, appID, flags string) string {
	container := "-project"
	if strings.HasSuffix(how.Container, ".xcworkspace") {
		container = "-workspace"
	}
	build := strings.Join([]string{"xcodebuild", container, quote(how.Container), "-scheme", quote(how.Scheme),
		"-configuration", quote(how.Configuration), "-destination", quote("id=" + device)}, " ") + flags
	return strings.Join([]string{
		explained(build+" -quiet build", "Validate plug-in", "This project has a package plug-in Xcode hasn't been told to trust. Open the project in Xcode, build it once and choose Trust & Enable."),
		"app=$(" + build + " -showBuildSettings 2>/dev/null | sed -n 's/^ *CODESIGNING_FOLDER_PATH = //p' | grep -F " + quote("/"+how.Product) + " | head -1)",
		`[ -d "$app" ] || { echo "The build finished, but its app wasn't found."; exit 1; }`,
		// A configuration can give the app an id of its own.
		`id=$(plutil -extract CFBundleIdentifier raw "$app/Info.plist" 2>/dev/null) || id=` + quote(appID),
		"echo Installing",
	}, "\n")
}

func building(how project.XcodeRun, name string) string {
	return "echo " + quote(fmt.Sprintf("Building %s (%s) for %s", strings.TrimSuffix(how.Product, ".app"), how.Configuration, name))
}

// simScript is the build, install and open, in sh whatever the user's shell.
func simScript(how project.XcodeRun, sim screens.Screen, appID string) string {
	return shell(
		building(how, sim.Name),
		xcodeBuild(how, sim.ID, appID, ""),
		"xcrun simctl bootstatus "+sim.ID+" -b >/dev/null",
		"xcrun simctl install "+sim.ID+` "$app"`,
		"xcrun simctl launch --terminate-running-process "+sim.ID+` "$id"`,
	)
}

// iphoneScript is simScript for a real iPhone or iPad. It looks for the phone
// before the build, which takes longer, and waits for a locked one, which
// opens nothing. Signing is the project's own, renewed as Xcode's Run does.
func iphoneScript(how project.XcodeRun, phone screens.Handset, appID string) string {
	on := " --device " + quote(phone.ID)
	return shell(
		"locked() {",
		"  xcrun devicectl device info lockState"+on+` --timeout 20 --json-output "$t/lock" >/dev/null 2>&1 || return 2`,
		`  [ "$(plutil -extract result.passcodeRequired raw "$t/lock" 2>/dev/null)" = true ]`,
		"}",
		"locked || [ $? = 1 ] || { echo "+quote(phone.Name+" can't be reached. Unlock it, on this network or a cable, and try again.")+"; exit 1; }",
		building(how, phone.Name),
		xcodeBuild(how, phone.UDID, appID, " -allowProvisioningUpdates"),
		"xcrun devicectl device install app"+on+` "$app" >/dev/null`,
		"if locked; then",
		"  echo "+quote("Unlock "+phone.Name+" to open it")+"; tries=0",
		"  while locked; do",
		`    tries=$((tries+1)); [ $tries -lt 40 ] || { echo "It's installed, but the phone stayed locked."; exit 1; }; sleep 2`,
		"  done",
		"fi",
		"xcrun devicectl device process launch --terminate-existing"+on+` "$id" >/dev/null`,
		"echo Opened",
	)
}

// studioJava is the JDK Android Studio brings, for a machine with no other.
const studioJava = "/Applications/Android Studio.app/Contents/jbr/Contents/Home"

// androidScript is simScript for an Android emulator or phone, through the
// project's own Gradle. An install signed with another key is refused, never
// removed. An emulator starts during the build; a phone is there before it.
func androidScript(how project.GradleRun, in screens.Install, phone bool, configuration string) string {
	if configuration == "" {
		configuration = "debug"
	}
	adb, sdk := screens.AndroidTools()
	adb = quote(adb)
	variant := strings.ToUpper(configuration[:1]) + configuration[1:]
	gradle := "/bin/sh " + quote(how.Wrapper) + " -p " + quote(how.Module) + " --console=plain -q "
	prop, tries, missing := "ro.boot.qemu.avd_name", 90, "The emulator didn't start."
	if phone {
		prop, tries, missing = "ro.serialno", 3, in.Screen.Name+" can't be reached. Connect it for debugging and try again."
	}
	find := strings.Join([]string{
		"unset ANDROID_SERIAL; tries=0",
		`while [ -z "$ANDROID_SERIAL" ]; do`,
		"  for s in $(" + adb + " devices | sed -n 's/^\\([^[:space:]]*\\)[[:space:]]*device$/\\1/p'); do",
		`    [ "$(` + adb + ` -s $s shell 'getprop ` + prop + `; getprop sys.boot_completed' </dev/null | tr -d '\r' | tr '\n' ' ')" = ` + quote(in.Screen.ID+" 1 ") + ` ] && export ANDROID_SERIAL=$s`,
		"  done",
		`  if [ -z "$ANDROID_SERIAL" ]; then tries=$((tries+1)); [ $tries -lt ` + strconv.Itoa(tries) + ` ] || { echo ` + quote(missing) + `; exit 1; }; sleep 2; fi`,
		"done",
	}, "\n")
	before, after := ":", find
	if phone {
		before, after = find, ":"
	}
	return shell(
		before,
		"echo "+quote(fmt.Sprintf("Building %s (%s) for %s", in.App, variant, in.Screen.Name)),
		`if [ -z "$JAVA_HOME" ] && ! java -version >/dev/null 2>&1; then export JAVA_HOME=`+quote(studioJava)+"; fi",
		`[ -n "$ANDROID_HOME" ] || export ANDROID_HOME=`+quote(sdk),
		gradle+quote("assemble"+variant),
		"echo Installing",
		after,
		explained(gradle+quote("install"+variant), "INSTALL_FAILED_UPDATE_INCOMPATIBLE", in.Screen.Name+" has a copy of "+in.App+" signed with another key, from a store or another computer. It has to be uninstalled there first, which erases its data."),
		// am opens a screen by its name, which the device knows.
		adb+" shell "+quote("am start -n \"$(cmd package resolve-activity --brief -a android.intent.action.MAIN -c android.intent.category.LAUNCHER "+in.BundleID+" | tail -n 1)\"")+" </dev/null >/dev/null",
		"echo Opened",
	)
}

// shell is lines as one sh command that ends at the first to fail, whatever
// the user's own shell, with a folder of its own at $t.
func shell(lines ...string) string {
	return "/bin/sh -c " + quote("set -e\nt=$(mktemp -d); trap 'rm -rf \"$t\"' EXIT\n"+strings.Join(lines, "\n"))
}

// explained is command, followed by why in plain words when it fails saying sign.
func explained(command, sign, why string) string {
	return "{ " + command + ` 2>&1 && touch "$t/done"; } | tee "$t/log"` + "\n" +
		`[ -f "$t/done" ] || { ! grep -q ` + quote(sign) + ` "$t/log" || echo ` + quote(why) + "; exit 1; }\n" + `rm "$t/done"`
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
