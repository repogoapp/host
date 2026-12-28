package screens

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRefreshedReadsNameAndStateOrGivesUp(t *testing.T) {
	dir := t.TempDir()
	put := func(body string) {
		if err := os.WriteFile(filepath.Join(dir, "device.plist"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sims := []Screen{{ID: "a", Name: "Old", State: StateShutdown, data: filepath.Join(dir, "data")}}
	if _, ok := refreshed(sims); ok {
		t.Fatal("a missing device.plist must ask simctl")
	}
	put("<dict><key>name</key>\n<string>iPhone</string><key>state</key>\n<integer>3</integer></dict>")
	if got, ok := refreshed(sims); !ok || got[0].Name != "iPhone" || !got[0].Booted() || sims[0].Name != "Old" {
		t.Fatalf("refreshed = %+v, %v (kept %+v)", got, ok, sims)
	}
	first := Screen{ID: "b", Name: "Zed", State: StateShutdown, data: sims[0].data}
	other := filepath.Join(t.TempDir(), "device.plist")
	if err := os.WriteFile(other, []byte("<dict><key>name</key>\n<string>Air</string><key>state</key>\n<integer>1</integer></dict>"), 0o644); err != nil {
		t.Fatal(err)
	}
	renamed := Screen{ID: "c", Name: "Zoe", State: StateShutdown, data: filepath.Join(filepath.Dir(other), "data")}
	if got, ok := refreshed([]Screen{first, renamed}); !ok || got[0].ID != "c" {
		t.Fatalf("a rename must move it to its place by name: %+v", got)
	}
	put("<dict><key>name</key>\n<string>iPhone</string><key>state</key>\n<integer>9</integer></dict>")
	if _, ok := refreshed(sims); ok {
		t.Fatal("an unknown state must ask simctl")
	}
}

func TestLastMatchFindsAPathWhereverItSits(t *testing.T) {
	const path = "/Build/Release-iphonesimulator/App.build/a.o"
	for _, at := range []int{0, 1<<20 - 20, 1 << 20, 2<<20 - 10, 3 << 20} {
		data := []byte(strings.Repeat("x", at) + path + strings.Repeat("y", 3<<20-at))
		if got := lastMatch(bytes.NewReader(data), int64(len(data)), simProducts); got != "Release" {
			t.Errorf("at %d: %q", at, got)
		}
	}
	watch := "/Build/Debug-watchsimulator/App.build/a.o"
	if got := lastMatch(strings.NewReader(watch), int64(len(watch)), simProducts); got != "Debug" {
		t.Errorf("a watch app: %q", got)
	}
	if got := lastMatch(strings.NewReader("nothing"), 7, simProducts); got != "" {
		t.Errorf("no path: %q", got)
	}
}

func TestBinarySaysHowAndWhenItWasBuilt(t *testing.T) {
	var c simCache
	app := filepath.Join(t.TempDir(), "Shop.app")
	if how, at := c.binary(app); how != "" || at != 0 {
		t.Fatalf("no binary: %q, %d", how, at)
	}
	if err := os.Mkdir(app, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, "Shop"), []byte("/Build/Debug-iphonesimulator/App.build/a.o"), 0o755); err != nil {
		t.Fatal(err)
	}
	built := time.UnixMilli(1_700_000_000_000)
	if err := os.Chtimes(filepath.Join(app, "Shop"), built, built); err != nil {
		t.Fatal(err)
	}
	for range 2 { // read, then kept
		if how, at := c.binary(app); how != "debug" || at != built.UnixMilli() {
			t.Fatalf("got %q, %d", how, at)
		}
	}
}
