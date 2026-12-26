package apps

import (
	"crypto/sha256"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/repogoapp/host/internal/project"
	"github.com/repogoapp/host/internal/screens"
)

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
		gradleTools(sdk),
		gradle(how)+quote("assemble"+variant),
		"echo Installing; step installing",
		after,
		explained(gradle(how)+quote("install"+variant), "INSTALL_FAILED_UPDATE_INCOMPATIBLE", in.Screen.Name+" has a copy of "+in.App+" signed with another key, from a store or another computer. It has to be uninstalled there first, which erases its data."),
		"step opening",
		// am opens a screen by its name, which the device knows.
		adb+" shell "+quote("am start -n \"$(cmd package resolve-activity --brief -a android.intent.action.MAIN -c android.intent.category.LAUNCHER "+in.BundleID+" | tail -n 1)\"")+" </dev/null >/dev/null",
		"echo Opened",
	)
}

// gradleTools has Gradle find a JDK and the Android SDK where the user's shell names none.
func gradleTools(sdk string) string {
	return `if [ -z "$JAVA_HOME" ] && ! java -version >/dev/null 2>&1; then export JAVA_HOME=` + quote(studioJava) + "; fi\n" +
		`[ -n "$ANDROID_HOME" ] || export ANDROID_HOME=` + quote(sdk)
}

// gradle runs the project's own Gradle on the app's module, up to its task.
func gradle(how project.GradleRun) string {
	return "/bin/sh " + quote(how.Wrapper) + " -p " + quote(how.Module) + " --console=plain -q "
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
		"step opening",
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

// simScript is the build, install and open, in sh whatever the user's shell.
func simScript(how project.XcodeRun, sim screens.Screen, appID string) string {
	return shell(
		building(how, sim.Name),
		xcodeBuild(how, sim.ID, appID, ""),
		"xcrun simctl bootstatus "+sim.ID+" -b >/dev/null",
		"xcrun simctl install "+sim.ID+` "$app"`,
		"step opening",
		"xcrun simctl launch --terminate-running-process "+sim.ID+` "$id"`,
	)
}

// shell is lines as one sh command that ends at the first to fail, whatever
// the user's own shell, with a folder of its own at $t and step to mark its steps.
func shell(lines ...string) string {
	return "/bin/sh -c " + quote("set -e\nt=$(mktemp -d); trap 'rm -rf \"$t\"' EXIT\n"+markStep+"\n"+strings.Join(lines, "\n")+"\nstep done")
}

// explained is command, followed by why in plain words when it fails saying sign.
func explained(command, sign, why string) string {
	return "{ " + command + ` 2>&1 && touch "$t/done"; } | tee "$t/log"` + "\n" +
		`[ -f "$t/done" ] || { ! grep -q ` + quote(sign) + ` "$t/log" || echo ` + quote(why) + "; exit 1; }\n" + `rm "$t/done"`
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func building(how project.XcodeRun, name string) string {
	return "echo " + quote(fmt.Sprintf("Building %s (%s) for %s", strings.TrimSuffix(how.Product, ".app"), how.Configuration, name))
}

// xcodeBuild builds for the device xcodebuild knows by that id, leaving the
// app's path in $app and its id in $id. It builds where Xcode does, so what
// Xcode already built is reused.
func xcodeBuild(how project.XcodeRun, device, appID, flags string) string {
	build := xcodebuild(how, "id="+device) + flags
	return strings.Join([]string{
		xcodeTurn(how, build+" -quiet build"),
		"app=$(" + build + " -showBuildSettings 2>/dev/null | sed -n 's/^ *CODESIGNING_FOLDER_PATH = //p' | grep -F " + quote("/"+how.Product) + " | head -1)",
		`[ -d "$app" ] || { echo "The build finished, but its app wasn't found."; exit 1; }`,
		// A configuration can give the app an id of its own.
		`id=$(plutil -extract CFBundleIdentifier raw "$app/Info.plist" 2>/dev/null) || id=` + quote(appID),
		"echo Installing; step installing",
	}, "\n")
}

// xcodebuild is the command for how, up to its flags and action.
func xcodebuild(how project.XcodeRun, destination string) string {
	container := "-project"
	if strings.HasSuffix(how.Container, ".xcworkspace") {
		container = "-workspace"
	}
	return strings.Join([]string{"xcodebuild", container, quote(how.Container), "-scheme", quote(how.Scheme),
		"-configuration", quote(how.Configuration), "-destination", quote(destination)}, " ")
}

// xcodeTurn runs an xcodebuild command once the project's other builds here are done.
func xcodeTurn(how project.XcodeRun, command string) string {
	// Xcode fails a second build in the same folder rather than wait for the first.
	lock := "/usr/bin/lockf -k "
	file := fmt.Sprintf("/tmp/repogo-xcodebuild-%d-%x", os.Getuid(), sha256.Sum256([]byte(how.Container)))[:60]
	return strings.Join([]string{
		"lock=; if [ -x /usr/bin/lockf ]; then",
		"  lock='" + lock + file + "'",
		"  " + lock + "-t 0 " + file + ` true 2>/dev/null || echo "Waiting for this project's other build to finish"`,
		"fi",
		explained("$lock "+command, "Validate plug-in", "This project has a package plug-in Xcode hasn't been told to trust. Open the project in Xcode, build it once and choose Trust & Enable."),
	}, "\n")
}
