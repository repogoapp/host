package plugins

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"time"
)

// BunVersion is the Bun the host runs plugins on. Bun 1.4 is the first that can
// end a Worker stuck in a loop (plan 534). Raising it means new digests below.
const BunVersion = "1.4.5"

// bunDigests are the SHA-256 of each release zip, from the release's
// SHASUMS256.txt, so a download is checked against what this build expects.
// x64 takes the baseline builds, which run on CPUs without AVX2.
var bunDigests = map[string]string{
	"bun-darwin-aarch64":          "b5d6bc2e13caf14e57c89661e89efd073ff16165b41bfe43882616410609cd10",
	"bun-darwin-x64-baseline":     "fb0121739a7e80e7511b6bfe4d2116422b48ba18a013acadef0c425348e95891",
	"bun-linux-aarch64":           "18656a3bf0ea5641f5796ae4213b75255579a70a0fded2f337933785568cdf84",
	"bun-linux-aarch64-musl":      "d655765d3a0c0fdf707e27c7aa1a4f2c84f1bbc1f759db7e6e3d3c5be414396c",
	"bun-linux-x64-baseline":      "dcb23a18a1c2fff12d57bcef696dbbb42eb67fde29f43816ecb595459a24c463",
	"bun-linux-x64-musl-baseline": "96fb94108eed872ff623ed39007d6b5699a83a5d0086fcfba84921c18145e3e6",
	"bun-windows-aarch64":         "41f57d49c3c6811888d9633c569e40b4eb1f7e92b5e5336e3abd3af03187d77a",
	"bun-windows-x64-baseline":    "3c081c73865e7a3453a9d514cc2ba3d699880621bcf67bb17241ff5194cb1d4b",
}

// bunReleases is where the zips are downloaded from; tests point it elsewhere.
var bunReleases = "https://github.com/oven-sh/bun/releases/download"

const bunDownloadTimeout = 5 * time.Minute

// Bun is the host's own copy of Bun, kept in Dir apart from the user's: plugins
// run on it, and the user's `bun`, PATH and projects are never touched. A
// missing copy is downloaded on first use; when that fails, plugins run on the
// user's Bun instead, so a host offline at first start still runs them.
type Bun struct {
	// Dir holds one folder per version; only BunVersion's is kept.
	Dir string
	Log *slog.Logger

	mu sync.Mutex
}

// Path is the Bun to run plugins with: the host's copy, downloaded if missing,
// else the user's. A nil Bun is the user's.
func (b *Bun) Path(ctx context.Context) (string, error) {
	if b == nil || b.Dir == "" {
		return bunPath()
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	path, err := b.ensure(ctx)
	if err == nil {
		return path, nil
	}
	user, userErr := bunPath()
	if userErr != nil {
		return "", fmt.Errorf("plugins: could not download Bun %s: %w", BunVersion, err)
	}
	b.log().Warn("plugins: running on the user's Bun; the host's copy could not be downloaded", "version", BunVersion, "err", err, "bun", user)
	return user, nil
}

func (b *Bun) log() *slog.Logger {
	if b.Log != nil {
		return b.Log
	}
	return slog.New(slog.DiscardHandler)
}

// ensure returns this version's binary, downloading it when it's missing, and
// removes other versions' folders.
func (b *Bun) ensure(ctx context.Context) (string, error) {
	asset, ok := bunAsset(runtime.GOOS, runtime.GOARCH, isMusl())
	if !ok {
		return "", fmt.Errorf("no Bun build for %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	folder := filepath.Join(b.Dir, "bun-"+BunVersion)
	binary := filepath.Join(folder, bunBinaryName())
	if info, err := os.Stat(binary); err == nil && info.Mode().IsRegular() {
		return binary, nil
	}
	if err := os.MkdirAll(b.Dir, 0o700); err != nil {
		return "", err
	}
	b.log().Info("plugins: downloading Bun for plugins", "version", BunVersion, "asset", asset)
	body, err := download(ctx, fmt.Sprintf("%s/bun-v%s/%s.zip", bunReleases, BunVersion, asset))
	if err != nil {
		return "", err
	}
	if sum := sha256.Sum256(body); hex.EncodeToString(sum[:]) != bunDigests[asset] {
		return "", fmt.Errorf("%s.zip does not match its expected SHA-256", asset)
	}
	exe, err := unzipBinary(body, bunBinaryName())
	if err != nil {
		return "", fmt.Errorf("%s.zip: %w", asset, err)
	}
	// Write beside, then rename, so a half-written binary is never run.
	stage, err := os.MkdirTemp(b.Dir, ".bun-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(stage)
	if err := os.WriteFile(filepath.Join(stage, bunBinaryName()), exe, 0o755); err != nil {
		return "", err
	}
	if err := os.RemoveAll(folder); err != nil {
		return "", err
	}
	if err := os.Rename(stage, folder); err != nil {
		return "", err
	}
	b.prune(folder)
	return binary, nil
}

// prune removes the folders of other Bun versions.
func (b *Bun) prune(keep string) {
	entries, err := os.ReadDir(b.Dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		path := filepath.Join(b.Dir, e.Name())
		if e.IsDir() && path != keep && len(e.Name()) > 4 && e.Name()[:4] == "bun-" {
			_ = os.RemoveAll(path)
		}
	}
}

// bunAsset names the release zip for a platform, without ".zip".
func bunAsset(goos, goarch string, musl bool) (string, bool) {
	arch := map[string]string{"arm64": "aarch64", "amd64": "x64"}[goarch]
	if arch == "" {
		return "", false
	}
	name := "bun-" + goos + "-" + arch
	if goos == "linux" && musl {
		name += "-musl"
	}
	if arch == "x64" {
		name += "-baseline"
	}
	_, ok := bunDigests[name]
	return name, ok
}

// isMusl reports a Linux whose C library is musl (Alpine), which needs Bun's
// musl build.
func isMusl() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	matches, _ := filepath.Glob("/lib/ld-musl-*")
	return len(matches) > 0
}

func bunBinaryName() string {
	if runtime.GOOS == "windows" {
		return "bun.exe"
	}
	return "bun"
}

func download(ctx context.Context, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, bunDownloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: %s", url, resp.Status)
	}
	// Bun's zips are about 25–40 MB; refuse anything far larger.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 200<<20))
	if err != nil {
		return nil, err
	}
	return body, nil
}

// unzipBinary reads the one file named name from a release zip, which keeps it
// in a folder named after the asset.
func unzipBinary(body []byte, name string) ([]byte, error) {
	r, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return nil, err
	}
	for _, f := range r.File {
		if filepath.Base(f.Name) != name || f.FileInfo().IsDir() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		return io.ReadAll(io.LimitReader(rc, 500<<20))
	}
	return nil, errors.New("no " + name + " inside")
}
