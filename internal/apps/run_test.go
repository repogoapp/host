//go:build !windows

package apps

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/repogoapp/host/internal/project"
	"github.com/repogoapp/host/internal/screens"
)

// The script against stand-in Xcode tools: it installs what the build made,
// names and paths with quotes and spaces included, and stops at a failed build.
func TestSimScript(t *testing.T) {
	dir := t.TempDir()
	app := filepath.Join(dir, "Products", "Ana's Shop.app")
	if err := os.MkdirAll(app, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"xcodebuild": `case "$*" in *-showBuildSettings*) echo "    CODESIGNING_FOLDER_PATH = /x/Widget.appex"; echo "    CODESIGNING_FOLDER_PATH = $APP";; *) echo "build $*" >> "$CALLS"; exit $BUILD;; esac`,
		"xcrun":      `echo "$*" >> "$CALLS"`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := simScript(project.XcodeRun{Container: "/p/Ana's.xcworkspace", Scheme: "Shop Dev", Configuration: "Release", Product: "Ana's Shop.app"},
		screens.Screen{ID: "SIM", Name: "Ana's iPhone"}, "app.shop")
	run := func(build string) (string, error) {
		calls := filepath.Join(dir, "calls"+build)
		cmd := exec.Command("/bin/sh", "-c", script)
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "APP="+app, "CALLS="+calls, "BUILD="+build)
		out, err := cmd.CombinedOutput()
		if !strings.Contains(string(out), "Building Ana's Shop (Release) for Ana's iPhone") {
			t.Fatalf("log: %s", out)
		}
		got, _ := os.ReadFile(calls)
		return string(got), err
	}

	got, err := run("0")
	want := "build -workspace /p/Ana's.xcworkspace -scheme Shop Dev -configuration Release -destination id=SIM -quiet build\n" +
		"simctl bootstatus SIM -b\nsimctl install SIM " + app + "\nsimctl launch --terminate-running-process SIM app.shop\n"
	if err != nil || got != want {
		t.Fatalf("err %v, got\n%s\nwant\n%s", err, got, want)
	}
	if got, err = run("65"); err == nil || strings.Contains(got, "install") {
		t.Fatalf("a failed build went on: err %v\n%s", err, got)
	}
}

// The emulator's: it waits for the right one to finish starting, installs on
// that one only, and never opens an app that didn't build.
func TestEmulatorScript(t *testing.T) {
	dir := t.TempDir()
	tools := filepath.Join(dir, "platform-tools")
	if err := os.MkdirAll(tools, 0o755); err != nil {
		t.Fatal(err)
	}
	gradlew := filepath.Join(dir, "Ana's gradlew")
	for path, body := range map[string]string{
		// emulator-5556 is Pixel_11, and has started by the second look.
		filepath.Join(tools, "adb"): `case "$*" in
devices) printf 'List of devices attached\nR5CT\tdevice\nemulator-5554\tdevice\nemulator-5556\tdevice\n';;
*R5CT*qemu*) printf '\r\n1\r\n';;
*R5CT*serialno*) printf 'R5CT\r\n1\r\n';;
*5554*getprop*) printf 'Pixel_11_Pro_Fold\r\n1\r\n';;
*5556*getprop*) [ -f "$CALLS.up" ] && printf 'Pixel_11\r\n1\r\n' || { touch "$CALLS.up"; printf 'Pixel_11\r\n\r\n'; };;
*) echo "adb $*" >> "$CALLS";;
esac`,
		gradlew: `echo "gradle $ANDROID_SERIAL $*" >> "$CALLS"
case "$BUILD $*" in signed*install*) echo "x INSTALL_FAILED_UPDATE_INCOMPATIBLE: x"; exit 1;; signed*) exit 0;; esac
exit $BUILD`,
	} {
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", tools+":"+os.Getenv("PATH"))
	script := androidScript(project.GradleRun{Wrapper: gradlew, Module: "/p/app"},
		screens.Install{App: "Shop", BundleID: "app.shop", Screen: screens.Screen{ID: "Pixel_11", Name: "Pixel 11"}}, false, "release")
	run := func(build string) (string, error) {
		calls := filepath.Join(dir, "calls"+build)
		cmd := exec.Command("/bin/sh", "-c", script)
		cmd.Env = append(os.Environ(), "CALLS="+calls, "BUILD="+build, "ANDROID_SERIAL=")
		out, err := cmd.CombinedOutput()
		if !strings.Contains(string(out), "Building Shop (Release) for Pixel 11") {
			t.Fatalf("log: %s", out)
		}
		got, _ := os.ReadFile(calls)
		return string(got), err
	}
	got, err := run("0")
	want := "gradle  -p /p/app --console=plain -q assembleRelease\ngradle emulator-5556 -p /p/app --console=plain -q installRelease\n" +
		"adb shell am start -n \"$(cmd package resolve-activity --brief -a android.intent.action.MAIN -c android.intent.category.LAUNCHER app.shop | tail -n 1)\"\n"
	if err != nil || got != want {
		t.Fatalf("err %v, got\n%s\nwant\n%s", err, got, want)
	}
	if got, err = run("1"); err == nil || strings.Contains(got, "install") {
		t.Fatalf("a failed build went on: err %v\n%s", err, got)
	}

	cmd := exec.Command("/bin/sh", "-c", script)
	cmd.Env = append(os.Environ(), "CALLS="+filepath.Join(dir, "refused"), "BUILD=signed", "ANDROID_SERIAL=")
	if out, err := cmd.CombinedOutput(); err == nil || !strings.Contains(string(out), "Pixel 11 has a copy of Shop signed with another key") {
		t.Fatalf("a refused install: err %v, said\n%s", err, out)
	}

	// A phone is found by its serial, before the build.
	script = androidScript(project.GradleRun{Wrapper: gradlew, Module: "/p/app"},
		screens.Install{App: "Shop", BundleID: "app.shop", Screen: screens.Screen{ID: "R5CT", Name: "Pixel 11"}}, true, "release")
	if err := os.Remove(filepath.Join(dir, "calls0")); err != nil {
		t.Fatal(err)
	}
	if got, err = run("0"); err != nil || !strings.HasPrefix(got, "gradle R5CT -p /p/app --console=plain -q assembleRelease\ngradle R5CT -p") {
		t.Fatalf("err %v, got\n%s", err, got)
	}
}

// An iPhone's: one out of reach isn't built for, and a locked one is waited for.
func TestIPhoneScript(t *testing.T) {
	dir := t.TempDir()
	app := filepath.Join(dir, "Shop.app")
	if err := os.MkdirAll(app, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"xcodebuild": `case "$*" in *-showBuildSettings*) echo "    CODESIGNING_FOLDER_PATH = $APP";; *) echo "build $*" >> "$CALLS";; esac`,
		// It's locked until the third look.
		"xcrun": `case "$*" in
*lockState*) [ -z "$AWAY" ] || exit 1; echo x >> "$CALLS.looks"; for a; do file=$a; done
[ $(wc -l < "$CALLS.looks") -ge 3 ] && l=false || l=true; echo $l > "$file";;
*) echo "$*" >> "$CALLS";; esac`,
		"plutil": `case "$*" in *passcodeRequired*) for a; do file=$a; done; cat "$file";; *) echo app.shop.debug;; esac`,
		"sleep":  "",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := iphoneScript(project.XcodeRun{Container: "/p/Shop.xcodeproj", Scheme: "Shop", Configuration: "Debug", Product: "Shop.app"},
		screens.Handset{ID: "PHONE", UDID: "0000-1", Name: "Ana's iPhone"}, "app.shop")
	run := func(away string) (string, string, error) {
		calls := filepath.Join(dir, "calls"+away)
		cmd := exec.Command("/bin/sh", "-c", script)
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "APP="+app, "CALLS="+calls, "AWAY="+away)
		out, err := cmd.CombinedOutput()
		got, _ := os.ReadFile(calls)
		return string(out), string(got), err
	}
	out, got, err := run("")
	want := "build -project /p/Shop.xcodeproj -scheme Shop -configuration Debug -destination id=0000-1 -allowProvisioningUpdates -quiet build\n" +
		"devicectl device install app --device PHONE " + app + "\ndevicectl device process launch --terminate-existing --device PHONE app.shop.debug\n"
	if err != nil || got != want || out != "Building Shop (Debug) for Ana's iPhone\nInstalling\nUnlock Ana's iPhone to open it\nOpened\n" {
		t.Fatalf("err %v, said\n%s\ngot\n%s\nwant\n%s", err, out, got, want)
	}
	if out, got, err = run("1"); err == nil || got != "" || !strings.Contains(out, "Ana's iPhone can't be reached") {
		t.Fatalf("built for a phone that's away: err %v, said\n%s\ngot\n%s", err, out, got)
	}
}

// Two builds of one project take turns: Xcode fails a second in the same folder.
func TestBuildsOfOneProjectTakeTurns(t *testing.T) {
	if _, err := os.Stat("/usr/bin/lockf"); err != nil {
		t.Skip("only macOS builds with Xcode")
	}
	dir := t.TempDir()
	app := filepath.Join(dir, "Shop.app")
	if err := os.MkdirAll(app, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"xcodebuild": `case "$*" in *-showBuildSettings*) echo "    CODESIGNING_FOLDER_PATH = $APP"; exit;; esac
mkdir "$APP/busy" || exit 65; sleep 0.3; rmdir "$APP/busy"`,
		"xcrun": "",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	how := project.XcodeRun{Container: filepath.Join(dir, "Shop.xcodeproj"), Scheme: "Shop", Configuration: "Debug", Product: "Shop.app"}
	var builds sync.WaitGroup
	for _, sim := range []string{"ONE", "TWO", "THREE"} {
		builds.Go(func() {
			cmd := exec.Command("/bin/sh", "-c", simScript(how, screens.Screen{ID: sim}, "app.shop"))
			cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "APP="+app)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Errorf("%s: %v\n%s", sim, err, out)
			}
		})
	}
	builds.Wait()
}

// Keep the first build running while a second request arrives.
func pendingBuild(t *testing.T) (*Service, string) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("only a Mac builds an iOS app")
	}
	proj, bin := xcodeProject(t), t.TempDir()
	pbx, err := os.OpenFile(filepath.Join(proj, "Shop.xcodeproj", "project.pbxproj"), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pbx.Close()
	if _, err := pbx.WriteString("\t\tP /* Project */ = {\n\t\t\tisa = PBXProject;\n\t\t\tbuildConfigurationList = L0 /* x */;\n\t\t};\n" +
		"\t\tL0 /* x */ = {\n\t\t\tisa = XCConfigurationList;\n\t\t\tbuildConfigurations = (\n\t\t\t\tC2 /* Debug */,\n\t\t\t\tC3 /* Release */,\n\t\t\t);\n\t\t};\n" +
		"\t\tC2 /* Debug */ = {\n\t\t\tisa = XCBuildConfiguration;\n\t\t\tname = Debug;\n\t\t};\n" +
		"\t\tC3 /* Release */ = {\n\t\t\tisa = XCBuildConfiguration;\n\t\t\tname = Release;\n\t\t};\n"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "xcodebuild"), []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	s := testService(t, openStore(t), func(d *Deps) {
		d.Apps = project.Apps
		d.Simulator = func(_ context.Context, id string) (screens.Screen, bool) {
			return screens.Screen{ID: id, Platform: screens.PlatformIOS}, true
		}
	})
	return s, proj
}

// Asking again for a build that's going answers it; asking for it another way is refused.
func TestRunAgainWhileBuilding(t *testing.T) {
	s, proj := pendingBuild(t)
	params := RunParams{Path: proj, ScreenID: "SIM", AppID: "app.shop"}
	first, err := s.Run(t.Context(), "d", params)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.d.Actions.Stop(first.Run.ID) })
	for configuration, want := range map[string]error{"": nil, "debug": nil, "Release": ErrBuilding} {
		params.Configuration = configuration
		got, err := s.Run(t.Context(), "d", params)
		if err != want || want == nil && got.Run.ID != first.Run.ID {
			t.Errorf("%q: run %q, %v; first was %q", configuration, got.Run.ID, err, first.Run.ID)
		}
	}
}

func TestPackageAgainWhileBuilding(t *testing.T) {
	s, proj := pendingBuild(t)
	params := PackageParams{Path: proj, Platform: screens.PlatformIOS, AppID: "app.shop"}
	first, err := s.Package("d", params)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.d.Actions.Stop(first.Run.ID) })
	if first.Run.ID == "" || first.File != filepath.Join(s.d.Packages, first.Run.ID, "app.ipa") {
		t.Fatalf("package destination: %+v", first)
	}
	if again, err := s.Package("d", params); err != nil || again.Run.ID != first.Run.ID || again.File != first.File {
		t.Fatalf("repeat package: %+v, %v", again, err)
	}
	params.AdHoc = true
	if _, err := s.Package("d", params); err != ErrBuilding {
		t.Fatalf("changed signing: got %v, want %v", err, ErrBuilding)
	}
}

// The packaged app is whole in its run's folder, and a failed build leaves none.
func TestIPhonePackage(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"xcodebuild": `echo "$DEVELOPER_DIR $*" >> "$CALLS"; [ "$BUILD" = 0 ] || exit "$BUILD"
while [ "$1" != -archivePath ]; do shift; done; mkdir -p "$2/Products/Applications/Ana's Shop.app"`,
		"zip": `ls Payload > "$2"`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := iphonePackage(project.XcodeRun{Container: "/p/Ana's.xcodeproj", Scheme: "Shop", Configuration: "Debug", Product: "Ana's Shop.app"},
		PackageParams{Xcode: "/X.app"})
	for _, build := range []string{"0", "65"} {
		calls := filepath.Join(dir, "calls"+build)
		cmd := exec.Command("/bin/sh", "-c", script)
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "CALLS="+calls, "BUILD="+build,
			packagesEnv+"="+dir, "REPOGO_RUN_ID=run"+build)
		out, err := cmd.CombinedOutput()
		made, _ := os.ReadFile(filepath.Join(dir, "run"+build, "app.ipa"))
		if build != "0" {
			if err == nil || made != nil {
				t.Fatalf("a failed build left %q: %v", made, err)
			}
			continue
		}
		if err != nil || string(made) != "Ana's Shop.app\n" {
			t.Fatalf("err %v, made %q, said\n%s", err, made, out)
		}
		got, _ := os.ReadFile(calls)
		if want := "/X.app/Contents/Developer -project /p/Ana's.xcodeproj -scheme Shop -configuration Debug -destination generic/platform=iOS -archivePath "; !strings.HasPrefix(string(got), want) {
			t.Fatalf("called %s", got)
		}
	}
}

// The APK is the variant's own, never its tests', wherever the project builds to.
func TestAndroidPackage(t *testing.T) {
	root := t.TempDir()
	how := project.GradleRun{Wrapper: filepath.Join(root, "gradlew"), Module: filepath.Join(root, "apps", "shop"), Name: "Shop"}
	outputs := filepath.Join(root, "build", "shop", "outputs", "apk")
	put := func(path, body string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	put(how.Wrapper, "")
	for folder, variant := range map[string]string{"release": "release", "debug": "debug", "androidTest/release": "release"} {
		put(filepath.Join(outputs, folder, "output-metadata.json"), "{\n  \"variantName\": \""+variant+"\",\n  \"outputFile\": \"shop.apk\"\n}")
		put(filepath.Join(outputs, folder, "shop.apk"), folder)
	}
	cmd := exec.Command("/bin/sh", "-c", androidPackage(how, "Release"))
	cmd.Env = append(os.Environ(), packagesEnv+"="+root, "REPOGO_RUN_ID=run")
	out, err := cmd.CombinedOutput()
	if made, _ := os.ReadFile(filepath.Join(root, "run", "app.apk")); err != nil || string(made) != "release" {
		t.Fatalf("err %v, made %q, said\n%s", err, made, out)
	}
	if _, err := os.Stat(filepath.Join(root, "run", "output-metadata.json")); err != nil {
		t.Fatal(err)
	}
}
