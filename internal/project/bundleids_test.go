package project

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestBundleIDsReadsXcodeAndExpoButNotBuilds(t *testing.T) {
	root := t.TempDir()
	put := func(rel, content string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	put("apps/ios/App.xcodeproj/project.pbxproj", `PRODUCT_BUNDLE_IDENTIFIER = app.example;
		PRODUCT_BUNDLE_IDENTIFIER = "$(PARENT).Clip";
		PRODUCT_BUNDLE_IDENTIFIER = app.example;`)
	put("mobile/app.json", `{"expo":{"ios":{"bundleIdentifier":"app.example.expo"}}}`)
	put("node_modules/dep/app.json", `{"expo":{"ios":{"bundleIdentifier":"dep.example"}}}`)
	put("ios/build/X.xcodeproj/project.pbxproj", `PRODUCT_BUNDLE_IDENTIFIER = built.example;`)
	put("a/b/c/d/Deep.xcodeproj/project.pbxproj", `PRODUCT_BUNDLE_IDENTIFIER = deep.example;`)

	got := BundleIDs(root)
	if want := []string{"app.example", "app.example.expo"}; !slices.Equal(got, want) {
		t.Fatalf("BundleIDs = %v, want %v", got, want)
	}
}
