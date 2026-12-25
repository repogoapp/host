package project

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// An app's code is its folder and the local packages it uses, those of its
// packages too, each once. An Android app sharing its iOS app's ID has none of them.
func TestCodeFolders(t *testing.T) {
	root := t.TempDir()
	for path, body := range map[string]string{
		"ios/Shop.xcodeproj/project.pbxproj": testPbx +
			"\t\tK1 /* x */ = {\n\t\t\tisa = XCLocalSwiftPackageReference;\n\t\t\trelativePath = ../Packages/UI;\n\t\t};\n" +
			"\t\tK2 /* x */ = {\n\t\t\tisa = XCLocalSwiftPackageReference;\n\t\t\trelativePath = Inside;\n\t\t};\n",
		"Packages/UI/Package.swift":  `dependencies: [.package(path: "../Kit"), .package(url: "https://x/y", from: "1.0.0")]`,
		"Packages/Kit/Package.swift": `dependencies: [.package(name: "UI", path: "../UI")]`,
		"ios/Inside/Package.swift":   ``,
		"droid/gradlew":              ``,
		"droid/app/build.gradle.kts": "plugins { id(\"com.android.application\") }\nandroid {\n  defaultConfig {\n    applicationId = \"app.shop\"\n  }\n}",
		"droid/app/src/main/a.kt":    ``,
	} {
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string][]string{"swift": {"ios", "Packages/Kit", "Packages/UI"}, "android": {"droid"}}
	apps, builds := Apps(root), BuildsOf(root)
	if len(apps) != 2 {
		t.Fatalf("apps = %+v", apps)
	}
	for _, a := range apps {
		got := builds.CodeFolders(a)
		for i := range got {
			got[i], _ = filepath.Rel(root, got[i])
		}
		if !slices.Equal(got, want[a.Kind]) {
			t.Errorf("%s: %v, want %v", a.Kind, got, want[a.Kind])
		}
	}
}
