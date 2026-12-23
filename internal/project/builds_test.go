package project

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

const testPbx = "\t\tP1 /* Project object */ = {\n\t\t\tisa = PBXProject;\n\t\t\tbuildConfigurationList = L1 /* x */;\n\t\t};\n" +
	"\t\tT1 /* Shop */ = {\n\t\t\tisa = PBXNativeTarget;\n\t\t\tbuildConfigurationList = L1 /* x */;\n\t\t\tname = Shop;\n\t\t\tproductReference = R1 /* Shop.app */;\n\t\t\tproductType = \"com.apple.product-type.application\";\n\t\t};\n" +
	"\t\tL1 /* x */ = {\n\t\t\tisa = XCConfigurationList;\n\t\t\tbuildConfigurations = (\n\t\t\t\tC1 /* Debug */,\n\t\t\t\tC2 /* Release */,\n\t\t\t);\n\t\t};\n" +
	"\t\tC1 /* Debug */ = {\n\t\t\tisa = XCBuildConfiguration;\n\t\t\tbuildSettings = {\n\t\t\t\tPRODUCT_BUNDLE_IDENTIFIER = app.shop;\n\t\t\t\tSDKROOT = iphoneos;\n\t\t\t};\n\t\t\tname = Debug;\n\t\t};\n" +
	"\t\tC2 /* Release */ = {\n\t\t\tisa = XCBuildConfiguration;\n\t\t\tbuildSettings = {\n\t\t\t\tPRODUCT_BUNDLE_IDENTIFIER = app.shop;\n\t\t\t\tSDKROOT = iphoneos;\n\t\t\t};\n\t\t\tname = Release;\n\t\t};\n"

func TestXcodeRun(t *testing.T) {
	root := t.TempDir()
	write := func(path, body string) {
		t.Helper()
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	proj := filepath.Join(root, "ios/Shop.xcodeproj")
	write("ios/Shop.xcodeproj/project.pbxproj", testPbx)
	if got, ok := BuildsOf(root).Xcode("app.shop", "Shop", ""); !ok || got != (XcodeRun{proj, "Shop", "Debug", "Shop.app"}) {
		t.Fatalf("no scheme kept: got %+v, %v", got, ok)
	}

	run := func(product string) string {
		return `<Scheme><LaunchAction buildConfiguration = "Debug"><BuildableProductRunnable><BuildableReference BuildableName = "` + product +
			`"></BuildableReference></BuildableProductRunnable></LaunchAction></Scheme>`
	}
	write("ios/Shop.xcodeproj/xcshareddata/xcschemes/Other.xcscheme", run("Other.app"))
	write("ios/Shop.xcodeproj/xcshareddata/xcschemes/Shop Dev.xcscheme", run("Shop.app"))
	if got := BuildsOf(root).Configurations("app.shop"); !slices.Contains(got, "Debug") || !slices.Contains(got, "Release") {
		t.Fatalf("configurations = %v", got)
	}
	if got, ok := BuildsOf(root).Xcode("app.shop", "Shop", "release"); !ok || got != (XcodeRun{proj, "Shop Dev", "Release", "Shop.app"}) {
		t.Fatalf("got %+v, %v", got, ok)
	}
	write("ios/Shop.xcodeproj/xcshareddata/xcschemes/shop.xcscheme", run("Shop.app"))
	if got, _ := BuildsOf(root).Xcode("app.shop", "Shop", ""); got.Scheme != "shop" {
		t.Fatalf("the app's own scheme not used: %+v", got)
	}
	for _, miss := range [][3]string{{"app.else", "Shop", ""}, {"app.shop", "Clip", ""}, {"app.shop", "Shop", "staging"}} {
		if got, ok := BuildsOf(root).Xcode(miss[0], miss[1], miss[2]); ok {
			t.Fatalf("%v: got %+v", miss, got)
		}
	}

	if got, ok := BuildsOf(root).Xcode("app.shop", "", ""); !ok || got.Product != "Shop.app" || got.Scheme != "shop" {
		t.Fatalf("never installed: got %+v, %v", got, ok)
	}
	write("ios/Shop.xcworkspace/contents.xcworkspacedata", "")
	if got, _ := BuildsOf(root).Xcode("app.shop", "Shop", ""); got.Container != filepath.Join(root, "ios/Shop.xcworkspace") {
		t.Fatalf("workspace not used: %+v", got)
	}
}

func TestGradleRun(t *testing.T) {
	root := t.TempDir()
	put := putter(t, root)
	put("android/app/build.gradle.kts", "android {\n    applicationId = \"com.shop.droid\"\n}")
	if got, ok := BuildsOf(root).Gradle("com.shop.droid"); ok {
		t.Fatalf("no wrapper, got %+v", got)
	}
	put("apps/expo/android/app/build.gradle", "  applicationId \"com.shop.deep\"")
	put("apps/expo/android/gradlew", "")
	if _, ok := BuildsOf(root).Gradle("com.shop.deep"); !ok {
		t.Fatal("a generated android folder's app wasn't found")
	}
	put("android/gradlew", "")
	want := GradleRun{filepath.Join(root, "android/gradlew"), filepath.Join(root, "android/app"), filepath.Base(root)}
	if got, ok := BuildsOf(root).Gradle("com.shop.droid"); !ok || got != want {
		t.Fatalf("got %+v, %v, want %+v", got, ok, want)
	}
}
