package micdriver

import (
	"os"
	"path/filepath"
	"testing"
)

func TestVersionReadsTheBundlesInfoPlist(t *testing.T) {
	bundle := filepath.Join(t.TempDir(), "RepoGoMic.driver")
	if err := os.MkdirAll(filepath.Join(bundle, "Contents"), 0o755); err != nil {
		t.Fatal(err)
	}
	plist := "<dict>\n\t<key>CFBundleShortVersionString</key>\n\t<string>9</string>\n" +
		"\t<key>CFBundleVersion</key>\n\t<string>3</string>\n</dict>"
	if err := os.WriteFile(filepath.Join(bundle, "Contents", "Info.plist"), []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := Version(bundle); got != "3" {
		t.Fatalf("version %q", got)
	}
	if got := Version(t.TempDir()); got != "" {
		t.Fatalf("no bundle: %q", got)
	}
}

// A development build installs the driver it's pointed at.
func TestBundledTakesADevelopmentDriver(t *testing.T) {
	t.Setenv(driverEnv, "/tmp/RepoGoMic.driver")
	if got, err := Bundled(); err != nil || got != "/tmp/RepoGoMic.driver" {
		t.Fatalf("%q %v", got, err)
	}
}

// Only a later whole-number build is an update: a host rolled back never
// offers to install an older driver.
func TestNewerComparesBuilds(t *testing.T) {
	for _, c := range []struct {
		installed, bundled string
		newer              bool
	}{
		{"1", "2", true}, {"2", "10", true}, {"10", "2", false}, {"2", "2", false},
		{"", "2", true}, {"2", "", false}, {"2", "x", false},
	} {
		if got := (Status{Installed: c.installed, Bundled: c.bundled}).Newer(); got != c.newer {
			t.Errorf("installed %q bundled %q: newer %v", c.installed, c.bundled, got)
		}
	}
}

func TestState(t *testing.T) {
	for _, c := range []struct {
		s    Status
		want string
	}{
		{Status{}, StateUnbundled},
		{Status{Bundled: "3"}, StateNotInstalled},
		{Status{Present: true, Installed: "3", Bundled: "3"}, StateRestart},
		{Status{Present: true, Installed: "2", Bundled: "3", Loaded: true}, StateUpdate},
		{Status{Present: true, Installed: "3", Bundled: "3", Loaded: true}, StateReady},
		{Status{Present: true, Installed: "3", Loaded: true}, StateReady},
	} {
		if got := c.s.State(); got != c.want {
			t.Errorf("%+v: got %s, want %s", c.s, got, c.want)
		}
	}
}

func TestOsascriptError(t *testing.T) {
	m := osascriptError.FindStringSubmatch("0:142: execution error: RepoGo Mic isn't signed by RepoGo; not installed. (1)")
	if m == nil || m[1] != "RepoGo Mic isn't signed by RepoGo; not installed." || m[2] != "1" {
		t.Fatalf("got %q", m)
	}
	if m := osascriptError.FindStringSubmatch("0:142: execution error: User canceled. (-128)"); m == nil || m[2] != "-128" {
		t.Fatalf("cancel: got %q", m)
	}
}
