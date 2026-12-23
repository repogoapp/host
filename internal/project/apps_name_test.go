package project

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAppleName(t *testing.T) {
	dir := t.TempDir()
	plist := func(body string) {
		if err := os.WriteFile(filepath.Join(dir, "Info.plist"), []byte("<dict>"+body+"</dict>"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	set := map[string]string{"TARGET_NAME": "shop", "PRODUCT_NAME": "$(TARGET_NAME)", "SRCROOT": dir, "INFOPLIST_FILE": "$(SRCROOT)/Info.plist"}
	for _, c := range []struct{ plist, key, value, want string }{
		{"", "", "", "shop"},
		{"<key>CFBundleName</key> <string>$(PRODUCT_NAME)</string>", "PRODUCT_NAME", "Shop", "Shop"},
		{"<key>CFBundleDisplayName</key>\n\t<string>Shop &amp; Go!</string>", "", "", "Shop & Go!"},
		{"<key>CFBundleDisplayName</key><string>$(SHOWN)</string>", "SHOWN", "Shown", "Shown"},
		{"<key>CFBundleDisplayName</key><string>In the plist</string>", "INFOPLIST_KEY_CFBundleDisplayName", "Don't Shop", "Don't Shop"},
	} {
		plist(c.plist)
		if c.key != "" {
			set[c.key] = c.value
		}
		if got := appleName(dir, set); got != c.want {
			t.Errorf("appleName with %q and %s = %q, want %q", c.plist, c.key, got, c.want)
		}
	}
}

func TestAndroidName(t *testing.T) {
	root := t.TempDir()
	write := func(path, body string) {
		path = filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	manifest := func(label string) string {
		return `<manifest><application android:icon="@mipmap/i" android:label="` + label + `"><activity android:label="Other"/></application></manifest>`
	}
	write("settings.gradle.kts", `rootProject.name = "Shop Root"`)
	write("own/src/main/AndroidManifest.xml", manifest("@string/app_name"))
	write("own/src/main/res/values/strings.xml", `<resources><string name="x">X</string><string name="app_name" translatable="false">Joe\'s Shop</string></resources>`)
	write("literal/AndroidManifest.xml", manifest("Shop &amp; Go"))
	write("elsewhere/AndroidManifest.xml", manifest("@string/kept_in_another_module"))
	for module, want := range map[string]string{"own": "Joe's Shop", "literal": "Shop & Go", "elsewhere": "Shop Root", "none": "Shop Root"} {
		if got := androidName(filepath.Join(root, module)); got != want {
			t.Errorf("androidName(%s) = %q, want %q", module, got, want)
		}
	}
}

func TestExpoName(t *testing.T) {
	for file, body := range map[string]string{
		"app.json":      `{"expo": {"name": "Shop", "slug": "shop"}}`,
		"app.config.ts": "export default {\n  name: \"Shop\",\n  plugins: [{ name: \"no\" }],\n}",
	} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := expoName(dir); got != "Shop" {
			t.Errorf("expoName from %s = %q", file, got)
		}
	}
}
