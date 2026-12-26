package grok

import (
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/clilogin"
)

func TestInstallOnlyTakesNpmsVerifiedTarball(t *testing.T) {
	digest := strings.Repeat("ab", 64)
	raw, _ := hex.DecodeString(digest)
	integrity := "sha512-" + base64.StdEncoding.EncodeToString(raw)
	answer := func(version, tarball, integrity string) []byte {
		return []byte(`{"name":"@xai-official/grok-darwin-arm64","version":"` + version + `","dist":{"tarball":"` + tarball + `","integrity":"` + integrity + `"}}`)
	}
	good := "https://registry.npmjs.org/@xai-official/grok-darwin-arm64/-/grok-darwin-arm64-1.0.112.tgz"
	b, err := parseBuild(answer("1.0.112", good, integrity), "grok-darwin-arm64")
	if err != nil || b.Version != "1.0.112" || b.SHA512 != digest || b.URL != good {
		t.Fatalf("%+v %v", b, err)
	}
	for name, bad := range map[string][]byte{
		"another host":    answer("1.0.112", "https://example.com/grok-darwin-arm64-1.0.112.tgz", integrity),
		"another package": answer("1.0.112", "https://registry.npmjs.org/@xai-official/grok-linux-x64/-/grok-linux-x64-1.0.112.tgz", integrity),
		"another version": answer("1.0.112", "https://registry.npmjs.org/@xai-official/grok-darwin-arm64/-/grok-darwin-arm64-1.0.111.tgz", integrity),
		"sha1 only":       answer("1.0.112", good, "sha1-abc"),
		"no version":      answer("latest", good, integrity),
	} {
		if _, err := parseBuild(bad, "grok-darwin-arm64"); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// The release pins each system's build; a system it names none for, or an
// odd version, installs nothing.
func TestTheReleasePinsEachSystemsBuild(t *testing.T) {
	release := []byte(`{"name":"@xai-official/grok","version":"1.0.112","optionalDependencies":{"@xai-official/grok-darwin-arm64":"1.0.112","@xai-official/grok-linux-x64":"latest"}}`)
	if got, err := parsePin(release, "grok-darwin-arm64"); err != nil || got != "1.0.112" {
		t.Fatalf("%q %v", got, err)
	}
	for _, pkg := range []string{"grok-linux-x64", "grok-win32-arm64"} {
		if got, err := parsePin(release, pkg); err == nil {
			t.Errorf("%s pinned %q", pkg, got)
		}
	}
}

func TestEverySystemNamesItsPackage(t *testing.T) {
	for _, c := range []struct{ goos, goarch, want string }{
		{"darwin", "arm64", "grok-darwin-arm64"},
		{"darwin", "amd64", "grok-darwin-x64"},
		{"linux", "arm64", "grok-linux-arm64"},
		{"windows", "amd64", "grok-win32-x64"},
	} {
		if got, err := platform(c.goos, c.goarch); err != nil || got != c.want {
			t.Errorf("%s/%s: %q %v", c.goos, c.goarch, got, err)
		}
	}
	if _, err := platform("freebsd", "amd64"); err == nil {
		t.Error("freebsd has a package")
	}
}

func TestSignInReadsTheDevicePageAndCode(t *testing.T) {
	var c clilogin.Code
	for _, line := range []string{"", "To sign in, open this URL in your browser:", ""} {
		if loginLine(line, &c) {
			t.Fatalf("done at %q", line)
		}
	}
	if loginLine("  https://accounts.x.ai/oauth2/device?user_code=JRBK-6Q8A", &c) {
		t.Fatal("done before the code's own line")
	}
	if !loginLine("  JRBK-6Q8A", &c) || c.URL != "https://accounts.x.ai/oauth2/device?user_code=JRBK-6Q8A" || c.UserCode != "JRBK-6Q8A" {
		t.Fatalf("code %+v", c)
	}
}
