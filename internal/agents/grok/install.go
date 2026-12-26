package grok

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/repogoapp/host/internal/binfetch"
	"github.com/repogoapp/host/internal/clitool"
)

// xAI publishes grok to npm as a package per system
// (@xai-official/grok-darwin-arm64) holding the binary brotli-compressed.
// npm names each tarball's SHA-512, which x.ai's downloads don't, so the host
// installs from there, verified and without Node, at the version
// @xai-official/grok's latest pins (theirs lag on their own latest tag).

// registry is npm's; tests point it at a local server.
var registry = "https://registry.npmjs.org"

var (
	version = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
	sha512s = regexp.MustCompile(`^[0-9a-f]{128}$`)
)

// build is one platform package's newest version: its tarball and the
// tarball's SHA-512 in hex.
type build struct {
	Version, URL, SHA512 string
}

// newest asks the registry for the latest release and the system's build
// it pins.
func newest(ctx context.Context, goos, goarch string) (build, error) {
	pkg, err := platform(goos, goarch)
	if err != nil {
		return build{}, err
	}
	raw, err := binfetch.Fetch(ctx, registry+"/@xai-official/grok/latest")
	if err != nil {
		return build{}, err
	}
	pinned, err := parsePin(raw, pkg)
	if err != nil {
		return build{}, err
	}
	raw, err = binfetch.Fetch(ctx, registry+"/@xai-official/"+pkg+"/"+pinned)
	if err != nil {
		return build{}, err
	}
	b, err := parseBuild(raw, pkg)
	if err == nil && b.Version != pinned {
		err = fmt.Errorf("grok's npm package %s answered %s for %s", pkg, b.Version, pinned)
	}
	return b, err
}

// parsePin is the version of pkg the release names.
func parsePin(raw []byte, pkg string) (string, error) {
	var v struct {
		Version  string            `json:"version"`
		Optional map[string]string `json:"optionalDependencies"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return "", fmt.Errorf("grok's npm package: %w", err)
	}
	pinned := v.Optional["@xai-official/"+pkg]
	if !version.MatchString(pinned) {
		return "", fmt.Errorf("grok %s names no build for %s", v.Version, pkg)
	}
	return pinned, nil
}

// parseBuild reads the registry's answer for one version of pkg, refusing
// one that names a tarball from anywhere but that package or without a
// SHA-512.
func parseBuild(raw []byte, pkg string) (build, error) {
	var v struct {
		Version string `json:"version"`
		Dist    struct {
			Tarball   string `json:"tarball"`
			Integrity string `json:"integrity"`
		} `json:"dist"`
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return build{}, fmt.Errorf("grok's npm package: %w", err)
	}
	sum := ""
	if b64, ok := strings.CutPrefix(v.Dist.Integrity, "sha512-"); ok {
		if digest, err := base64.StdEncoding.DecodeString(b64); err == nil {
			sum = hex.EncodeToString(digest)
		}
	}
	want := "https://registry.npmjs.org/@xai-official/" + pkg + "/-/" + pkg + "-" + v.Version + ".tgz"
	if !version.MatchString(v.Version) || !sha512s.MatchString(sum) || v.Dist.Tarball != want {
		return build{}, fmt.Errorf("grok's npm package %s names an unexpected build", pkg)
	}
	return build{Version: v.Version, URL: v.Dist.Tarball, SHA512: sum}, nil
}

// platform is the npm package of grok's build for a system.
func platform(goos, goarch string) (string, error) {
	osName := map[string]string{"darwin": "darwin", "linux": "linux", "windows": "win32"}[goos]
	arch := map[string]string{"arm64": "arm64", "amd64": "x64"}[goarch]
	if osName == "" || arch == "" {
		return "", fmt.Errorf("%w: grok on %s/%s", binfetch.ErrUnsupported, goos, goarch)
	}
	return "grok-" + osName + "-" + arch, nil
}

// release is grok's build for a system, unpacked under
// ~/.local/share/grok/<version>, where ~/.local/bin/grok links its binary.
func release(ctx context.Context, goos, goarch string) (clitool.Package, error) {
	b, err := newest(ctx, goos, goarch)
	if err != nil {
		return clitool.Package{}, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return clitool.Package{URL: b.URL}, err
	}
	entry := "package/bin/grok"
	if goos == "windows" {
		entry += ".exe"
	}
	return clitool.Package{
		URL: b.URL, SHA256: b.SHA512,
		Dir:   filepath.Join(home, ".local", "share", "grok", b.Version),
		Entry: entry, Brotli: true,
	}, nil
}

// latestVersion is the registry's newest build for this system.
func latestVersion(ctx context.Context) (string, error) {
	b, err := newest(ctx, runtime.GOOS, runtime.GOARCH)
	return b.Version, err
}
