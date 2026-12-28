package apps

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/actions"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/project"
	"github.com/repogoapp/host/internal/screens"
)

// packagesKept is how long a packaged app waits for its caller to take it.
const packagesKept = 24 * time.Hour

type PackageParams struct {
	Path     string           `json:"path" doc:"The project's folder"`
	Platform screens.Platform `json:"platform"`
	AppID    string           `json:"app_id"`
	// Configuration is one of the project's; empty is its default.
	Configuration string `json:"configuration,omitempty"`
	AdHoc         bool   `json:"ad_hoc,omitempty" doc:"Sign an iOS app for ad hoc distribution, not development"`
	Xcode         string `json:"xcode,omitempty" doc:"The Xcode.app to build with; empty is the selected one"`
}

type PackageResult struct {
	Run actions.Run `json:"run"`
	// File is the .ipa or .apk, there once the run has exited with 0, for a day.
	File string `json:"file"`
}

// Package builds the app into a file a phone anywhere can install, as one of
// the project's action runs, and answers where the file is once the run has
// exited well. An Android one has Gradle's output-metadata.json beside it.
// One already going is answered, unless it was asked for another way.
func (s *Service) Package(caller device.ID, p PackageParams) (PackageResult, error) {
	dir, err := s.d.Paths.Contain(p.Path)
	if err != nil {
		return PackageResult{}, err
	}
	if indexOn(s.d.Apps(dir), p.Platform, p.AppID) < 0 {
		return PackageResult{}, ErrUnknownApp
	}
	if p.Xcode != "" {
		if info, err := os.Stat(developerDir(p.Xcode)); err != nil || !info.IsDir() {
			return PackageResult{}, ErrNoXcode
		}
	}
	cmd, file, ok := packageScript(s.d.Builds(dir), p)
	if !ok {
		return PackageResult{}, ErrCannotBuild
	}
	s.dropPackages()
	cmd = "env " + packagesEnv + "=" + quote(s.d.Packages) + " " + cmd
	run, err := s.d.Actions.StartCommand(caller, dir, "package_app "+string(p.Platform)+" "+p.AppID, cmd)
	if err != nil {
		return PackageResult{}, err
	}
	if s.differentCommand(run.ID, cmd) {
		return PackageResult{}, ErrBuilding
	}
	return PackageResult{Run: run, File: filepath.Join(s.d.Packages, run.ID, file)}, nil
}

// dropPackages removes what no caller took in time.
func (s *Service) dropPackages() {
	entries, err := os.ReadDir(s.d.Packages)
	if err != nil {
		s.d.Log.Warn("apps: packages not read", "err", err)
	}
	for _, e := range entries {
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > packagesKept {
			_ = os.RemoveAll(filepath.Join(s.d.Packages, e.Name()))
		}
	}
}

// indexOn is the app with that ID on platform: an iOS app and an Android one can share one.
func indexOn(apps []project.App, platform screens.Platform, id string) int {
	return slices.IndexFunc(apps, func(a project.App) bool {
		return slices.Contains(a.IDs, id) && slices.Contains(a.Platforms, string(platform))
	})
}

// platformWatch is a watch app's platform as its project says it. A watch
// simulator is an iOS screen of the watch form, so its apps are iOS ones.
const platformWatch screens.Platform = "watchos"

// platformOf is what an app must be built for to run on screen.
func platformOf(screen screens.Screen) screens.Platform {
	if screen.Form == screens.FormWatch {
		return platformWatch
	}
	return screen.Platform
}

// systems is what a platform's screens run, as a project names them.
var systems = map[screens.Platform][]screens.Platform{
	screens.PlatformIOS:     {screens.PlatformIOS, platformWatch},
	screens.PlatformAndroid: {screens.PlatformAndroid},
}

// systemsOf is the platform's systems an app runs on.
func systemsOf(a project.App, platform screens.Platform) []string {
	var on []string
	for _, system := range systems[platform] {
		if slices.Contains(a.Platforms, string(system)) {
			on = append(on, string(system))
		}
	}
	return on
}

// runsOn is whether an app is one of platform's: iOS's include its watches'.
func runsOn(a project.App, platform screens.Platform) bool { return len(systemsOf(a, platform)) > 0 }

func developerDir(xcode string) string { return filepath.Join(xcode, "Contents", "Developer") }

// packagesEnv names the folder a packaged app is left in, under its run's ID.
const packagesEnv = "REPOGO_PACKAGES"

// keepPackage leaves $t/out whole or not at all.
const keepPackage = `mv "$t/out" "$` + packagesEnv + `/$` + actions.RunIDEnv + `"`

// packageScript is the command that packages the app, and its file's name.
func packageScript(builds project.Builds, p PackageParams) (cmd, file string, ok bool) {
	known := configurations(builds, p.Platform, p.AppID)
	if p.Configuration != "" && !slices.ContainsFunc(known, func(c string) bool { return strings.EqualFold(c, p.Configuration) }) {
		return "", "", false
	}
	if p.Platform == screens.PlatformAndroid {
		how, ok := builds.Gradle(p.AppID)
		return androidPackage(how, p.Configuration), "app.apk", ok && known != nil
	}
	how, ok := builds.Xcode(p.AppID, "", p.Configuration)
	return iphonePackage(how, p), "app.ipa", ok && known != nil
}

// iphonePackage archives the app. For development it packs the app as it was
// signed: exporting signs it again with App Attest in production beside
// development push, a pair the relay refuses.
func iphonePackage(how project.XcodeRun, p PackageParams) string {
	var lines []string
	if p.Xcode != "" {
		lines = append(lines, "export DEVELOPER_DIR="+quote(developerDir(p.Xcode)))
	}
	lines = append(lines,
		building(how, "iPhone"),
		xcodeTurn(how, xcodebuild(how, "generic/platform=iOS")+` -archivePath "$t/app.xcarchive" -allowProvisioningUpdates -quiet archive`),
		`app=$(ls -d "$t"/app.xcarchive/Products/Applications/*.app 2>/dev/null | head -1)`,
		`[ -d "$app" ] || { echo "The build finished, but its archive holds no app."; exit 1; }`,
		"echo Packaging",
		`mkdir "$t/out"`,
	)
	if p.AdHoc {
		lines = append(lines,
			"echo "+quote(adHocOptions)+` > "$t/options.plist"`,
			// Xcode packs with rsync, which starts its peer from PATH: Homebrew's refuses its flags.
			`PATH=/usr/bin:/bin:/usr/sbin:/sbin xcodebuild -exportArchive -archivePath "$t/app.xcarchive" -exportPath "$t/export" -exportOptionsPlist "$t/options.plist" -allowProvisioningUpdates -quiet`,
			`mv "$t"/export/*.ipa "$t/out/app.ipa"`)
	} else {
		lines = append(lines,
			`mkdir "$t/Payload"`,
			`mv "$app" "$t/Payload/"`,
			`(cd "$t" && zip -qry out/app.ipa Payload)`)
	}
	return shell(append(lines, keepPackage, "echo Packaged")...)
}

const adHocOptions = `<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict><key>method</key><string>release-testing</string><key>signingStyle</key><string>automatic</string></dict></plist>`

// androidPackage assembles the app and takes the APK Gradle's metadata names,
// from the module's own build folder or the root's build/<module>.
func androidPackage(how project.GradleRun, configuration string) string {
	if configuration == "" {
		configuration = "debug"
	}
	configuration = strings.ToLower(configuration)
	variant := strings.ToUpper(configuration[:1]) + configuration[1:]
	outputs := quote(filepath.Join(how.Module, "build/outputs/apk")) + " " +
		quote(filepath.Join(filepath.Dir(how.Wrapper), "build", filepath.Base(how.Module), "outputs/apk"))
	_, sdk := screens.AndroidTools()
	return shell(
		"echo "+quote("Building "+how.Name+" ("+variant+") for Android"),
		gradleTools(sdk),
		gradle(how)+quote("assemble"+variant),
		// androidTest's APKs are instrumentation, not the app.
		"made=$(find "+outputs+` -name output-metadata.json ! -path '*androidTest*' -exec grep -q '"variantName": *"`+configuration+`"' {} \; -exec ls -t {} + 2>/dev/null | head -1)`,
		`[ -f "$made" ] || { echo "Gradle finished, but it made no APK."; exit 1; }`,
		`mkdir "$t/out"`,
		`cp "$(dirname "$made")/$(sed -n 's/.*"outputFile": *"\([^"]*\)".*/\1/p' "$made" | head -1)" "$t/out/app.apk"`,
		`cp "$made" "$t/out/"`,
		keepPackage,
		"echo Packaged",
	)
}
