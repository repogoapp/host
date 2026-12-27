package plugins

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// A kit InstallKit writes loads in Bun, both entries, and replaces npm's copy.
func TestInstallKitLoads(t *testing.T) {
	bun, err := bunPath()
	if err != nil {
		t.Skip("no bun")
	}
	sdk, _ := filepath.Abs("../../plugins-sdk")
	for _, tc := range []struct{ name, sdk string }{{"source", sdk}, {"bundled", ""}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.sdk == "" {
				if files, _ := kitFiles(""); len(files) == 0 {
					t.Skip("this build carries no kit (bun run build:runtime)")
				}
			}
			plugins := t.TempDir()
			// zod from the SDK's own install, so the test needs no network.
			modules := filepath.Join(plugins, "node_modules")
			os.MkdirAll(filepath.Join(modules, "@repogo", "plugins"), 0o755)
			os.WriteFile(filepath.Join(modules, "@repogo", "plugins", "index.js"), []byte("broken("), 0o644)
			if err := os.Symlink(filepath.Join(sdk, "node_modules", "zod"), filepath.Join(modules, "zod")); err != nil {
				t.Fatal(err)
			}
			if err := InstallKit(context.Background(), nil, plugins, tc.sdk); err != nil {
				t.Fatal(err)
			}
			for _, doc := range kitDocs {
				if _, err := os.Stat(filepath.Join(modules, "@repogo", "plugins", doc)); err != nil {
					t.Errorf("the kit lacks %s: %v", doc, err)
				}
			}
			stamp, _ := os.ReadFile(filepath.Join(modules, "@repogo", "plugins", kitMarker))
			// A second start finds this build's kit and leaves it.
			if err := InstallKit(context.Background(), nil, plugins, tc.sdk); err != nil {
				t.Fatal(err)
			}
			again, _ := os.ReadFile(filepath.Join(modules, "@repogo", "plugins", kitMarker))
			if len(stamp) == 0 || string(stamp) != string(again) {
				t.Fatalf("stamp %q then %q", stamp, again)
			}
			script := `const sdk = await import("@repogo/plugins"); const t = await import("@repogo/plugins/testing");
if (!sdk.definePlugin || !sdk.MethodError || !t.testRuntime) throw new Error("missing exports"); console.log("ok");`
			os.WriteFile(filepath.Join(plugins, "check.ts"), []byte(script), 0o644)
			cmd := exec.Command(bun, "check.ts")
			cmd.Dir = plugins
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
		})
	}
}

// Without a plugins folder there is nothing to install into.
func TestInstallKitNoPlugins(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plugins")
	if err := InstallKit(context.Background(), nil, dir, "../../plugins-sdk"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatal("made a plugins folder")
	}
}
