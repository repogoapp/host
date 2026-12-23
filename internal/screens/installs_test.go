package screens

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	if got := lastMatch(strings.NewReader("nothing"), 7, simProducts); got != "" {
		t.Errorf("no path: %q", got)
	}
}
