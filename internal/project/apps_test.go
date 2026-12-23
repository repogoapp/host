package project

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
)

func putter(t *testing.T, root string) func(rel, content string) {
	return func(rel, content string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// pbxproj is an app with a Clip, a widget and tests, laid out as Xcode writes it.
const pbxproj = "// !$*UTF8*$!\n{\n\tobjects = {\n" +
	"\t\tP1 /* Project object */ = {\n\t\t\tisa = PBXProject;\n\t\t\tbuildConfigurationList = L0 /* x */;\n\t\t};\n" +
	"\t\tT1 /* Shop */ = {\n\t\t\tisa = PBXNativeTarget;\n\t\t\tbuildConfigurationList = L1 /* x */;\n\t\t\tname = Shop;\n\t\t\tproductType = \"com.apple.product-type.application\";\n\t\t};\n" +
	"\t\tT2 /* Clip */ = {\n\t\t\tisa = PBXNativeTarget;\n\t\t\tbuildConfigurationList = L2 /* x */;\n\t\t\tname = Clip;\n\t\t\tproductType = \"com.apple.product-type.application.on-demand-install-capable\";\n\t\t};\n" +
	"\t\tT3 /* Widget */ = {\n\t\t\tisa = PBXNativeTarget;\n\t\t\tbuildConfigurationList = L3 /* x */;\n\t\t\tname = Widget;\n\t\t\tproductType = \"com.apple.product-type.app-extension\";\n\t\t};\n" +
	"\t\tC0 /* Debug */ = {\n\t\t\tisa = XCBuildConfiguration;\n\t\t\tbuildSettings = {\n\t\t\t\tSDKROOT = iphoneos;\n\t\t\t\tBASE = com.shop;\n\t\t\t};\n\t\t};\n" +
	"\t\tC1 /* Debug */ = {\n\t\t\tisa = XCBuildConfiguration;\n\t\t\tbuildSettings = {\n\t\t\t\tPRODUCT_BUNDLE_IDENTIFIER = \"$(BASE).app\";\n\t\t\t};\n\t\t};\n" +
	"\t\tC2 /* Debug */ = {\n\t\t\tisa = XCBuildConfiguration;\n\t\t\tbuildSettings = {\n\t\t\t\tPRODUCT_BUNDLE_IDENTIFIER = com.shop.app.Clip;\n\t\t\t};\n\t\t};\n" +
	"\t\tC3 /* Debug */ = {\n\t\t\tisa = XCBuildConfiguration;\n\t\t\tbuildSettings = {\n\t\t\t\tPRODUCT_BUNDLE_IDENTIFIER = com.shop.app.Widget;\n\t\t\t};\n\t\t};\n" +
	"\t\tL0 /* x */ = {\n\t\t\tisa = XCConfigurationList;\n\t\t\tbuildConfigurations = (\n\t\t\t\tC0 /* Debug */,\n\t\t\t);\n\t\t};\n" +
	"\t\tL1 /* x */ = {\n\t\t\tisa = XCConfigurationList;\n\t\t\tbuildConfigurations = (\n\t\t\t\tC1 /* Debug */,\n\t\t\t);\n\t\t};\n" +
	"\t\tL2 /* x */ = {\n\t\t\tisa = XCConfigurationList;\n\t\t\tbuildConfigurations = (\n\t\t\t\tC2 /* Debug */,\n\t\t\t);\n\t\t};\n" +
	"\t\tL3 /* x */ = {\n\t\t\tisa = XCConfigurationList;\n\t\t\tbuildConfigurations = (\n\t\t\t\tC3 /* Debug */,\n\t\t\t);\n\t\t};\n" +
	"\t};\n}\n"

func TestAppsFindsEachKindButNotBuildsOrLibraries(t *testing.T) {
	root := t.TempDir()
	put := putter(t, root)
	next := `{"name":"site","scripts":{"dev":"next dev"},"dependencies":{"next":"1"}}`
	put("package.json", next) // a monorepo's root, with no routes of its own
	put("apps/web/package.json", next)
	put("apps/web/app/page.tsx", "")
	put("apps/web/public/icon.png", "x")
	put("apps/ios/Shop.xcodeproj/project.pbxproj", pbxproj)
	put("apps/ios/Shop/Assets.xcassets/AppIcon.appiconset/icon.png", "x")
	put("apps/ios/Clip/Assets.xcassets/AppIcon.appiconset/icon.png", "larger")
	put("apps/android/app/build.gradle.kts", "android {\n    applicationId = \"com.shop.droid\"\n}")
	put("apps/android/build.gradle.kts", "alias(libs.plugins.android.application) apply false")
	put("apps/expo/package.json", `{"name":"mobile","scripts":{"start":"expo start"},"dependencies":{"expo":"1","react-native":"1"}}`)
	put("apps/expo/app.json", `{"expo":{"ios":{"bundleIdentifier":"com.shop.expo"}}}`)
	put("apps/expo/android/build.gradle", "  applicationId \"com.shop.expo.droid\"")
	put("packages/ui/package.json", `{"name":"ui","scripts":{"dev":"vite"},"devDependencies":{"vite":"1"}}`)
	put("node_modules/dep/package.json", next)
	put("node_modules/dep/app/page.tsx", "")

	at := func(rel string) string { return filepath.Join(root, filepath.FromSlash(rel)) }
	want := []App{
		{Name: "android", Kind: "android", Platforms: []string{"android"}, Path: at("apps/android/app"), IDs: []string{"com.shop.droid"}},
		{Name: "mobile", Kind: "expo", Platforms: []string{"ios", "android"}, Path: at("apps/expo"), IDs: []string{"com.shop.expo", "com.shop.expo.droid"}},
		{Name: "Shop", Kind: "swift", Platforms: []string{"ios"}, Path: at("apps/ios"), IDs: []string{"com.shop.app", "com.shop.app.Clip"},
			Icon: at("apps/ios/Shop/Assets.xcassets/AppIcon.appiconset/icon.png")},
		{Name: "site", Kind: "next", Platforms: []string{"web"}, Path: at("apps/web"), Icon: at("apps/web/public/icon.png")},
	}
	got := Apps(root)
	// The Android app is named for its project, here the temporary folder.
	want[0].Name = filepath.Base(root)
	for i := range got {
		got[i].proj, got[i].target, got[i].settings, got[i].configs, got[i].product = "", "", nil, nil, "" // TestXcodeRun's
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Apps =\n%+v\nwant\n%+v", got, want)
	}
}

// What Apps remembers must never hide a change.
func TestAppsSeesEachChangeOnTheNextCall(t *testing.T) {
	root := t.TempDir()
	put := putter(t, root)
	kinds := func() []string {
		var out []string
		for _, a := range Apps(root) {
			icon := ""
			if a.Icon != "" {
				icon = "+icon"
			}
			out = append(out, a.Name+":"+a.Kind+icon)
		}
		return out
	}
	expect := func(step string, want ...string) {
		t.Helper()
		if got := kinds(); !slices.Equal(got, want) {
			t.Fatalf("%s: %v, want %v", step, got, want)
		}
	}
	expect("empty")
	put("web/index.html", "")
	put("web/package.json", `{"name":"web","scripts":{"dev":"vite"},"devDependencies":{"vite":"1"}}`)
	expect("added", "web:vite")
	put("web/package.json", `{"name":"web","scripts":{"dev":"vite"},"devDependencies":{"vite":"1","vue":"1"}}`)
	expect("edited in place", "web:vite-vue")
	put("web/public/icon.png", "x")
	expect("icon added", "web:vite-vue+icon")
	if err := os.Rename(filepath.Join(root, "web"), filepath.Join(root, "site")); err != nil {
		t.Fatal(err)
	}
	if got := Apps(root); len(got) != 1 || got[0].Path != filepath.Join(root, "site") {
		t.Fatalf("renamed: %+v", got)
	}
	if err := os.RemoveAll(filepath.Join(root, "site")); err != nil {
		t.Fatal(err)
	}
	expect("deleted")
}

// An object of another kind before the first configuration doesn't take its place.
func TestXcodeConfigurationsAfterAnotherObject(t *testing.T) {
	object := func(id, comment, body string) string {
		return "\t\t" + id + " /* " + comment + " */ = {\n\t\t\tisa = " + body + "\n\t\t};\n"
	}
	apps := parseXcode("/p/Shop.xcodeproj", []byte(
		object("T1", "Shop", "PBXNativeTarget;\n\t\t\tbuildConfigurationList = L1 /* x */;\n\t\t\tname = Shop;\n\t\t\tproductType = \"com.apple.product-type.application\";")+
			object("P1", "Project object", "PBXProject;\n\t\t\tbuildConfigurationList = L1 /* x */;")+
			object("S1", "Sources", "PBXSourcesBuildPhase;\n\t\t\tfiles = (\n\t\t\t);")+
			object("C1", "Debug", "XCBuildConfiguration;\n\t\t\tbuildSettings = {\n\t\t\t};\n\t\t\tname = Debug;")+
			object("C2", "Release", "XCBuildConfiguration;\n\t\t\tbuildSettings = {\n\t\t\t};\n\t\t\tname = Release;")+
			object("L1", "x", "XCConfigurationList;\n\t\t\tbuildConfigurations = (\n\t\t\t\tC1 /* Debug */,\n\t\t\t\tC2 /* Release */,\n\t\t\t);")))
	if len(apps) != 1 || !slices.Equal(apps[0].configs, []string{"Debug", "Release"}) {
		t.Fatalf("got %+v", apps)
	}
}
