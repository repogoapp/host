package plugins

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeRelease serves a zip holding a fake bun for this platform, with
// bunReleases and the digest pointed at it, and counts the downloads.
func fakeRelease(t *testing.T, content string) *atomic.Int32 {
	t.Helper()
	asset, ok := bunAsset(runtime.GOOS, runtime.GOARCH, isMusl())
	if !ok {
		t.Skip("no Bun build for this platform")
	}
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	f, _ := w.Create(asset + "/" + bunBinaryName())
	_, _ = f.Write([]byte(content))
	_ = w.Close()
	body := buf.Bytes()
	sum := sha256.Sum256(body)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/bun-v"+BunVersion+"/"+asset+".zip" {
			http.NotFound(rw, r)
			return
		}
		hits.Add(1)
		_, _ = rw.Write(body)
	}))
	t.Cleanup(srv.Close)

	oldURL, oldDigest := bunReleases, bunDigests[asset]
	bunReleases, bunDigests[asset] = srv.URL, hex.EncodeToString(sum[:])
	t.Cleanup(func() { bunReleases, bunDigests[asset] = oldURL, oldDigest })
	return &hits
}

func TestBunDownloadsOnceIntoItsOwnFolder(t *testing.T) {
	hits := fakeRelease(t, "#!/bin/sh\necho fake\n")
	dir := t.TempDir()
	// An older version's folder is removed once the new one is in.
	old := filepath.Join(dir, "bun-1.3.11")
	if err := os.MkdirAll(old, 0o700); err != nil {
		t.Fatal(err)
	}
	b := &Bun{Dir: dir}

	path, err := b.Path(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(dir, "bun-"+BunVersion, bunBinaryName())
	if path != want {
		t.Fatalf("path = %q, want %q", path, want)
	}
	if got, _ := os.ReadFile(path); string(got) != "#!/bin/sh\necho fake\n" {
		t.Fatalf("binary = %q", got)
	}
	if info, _ := os.Stat(path); info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("binary is not executable: %v", info.Mode())
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("old version kept: %v", err)
	}

	if _, err := b.Path(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("downloads = %d, want 1", n)
	}
}

func TestBunRefusesAZipThatDoesNotMatch(t *testing.T) {
	fakeRelease(t, "fake")
	asset, _ := bunAsset(runtime.GOOS, runtime.GOARCH, isMusl())
	bunDigests[asset] = "00" // the cleanup restores the real one
	dir := t.TempDir()

	if _, err := (&Bun{Dir: dir}).ensure(context.Background()); err == nil {
		t.Fatal("a zip with the wrong digest was used")
	}
	if _, err := os.Stat(filepath.Join(dir, "bun-"+BunVersion)); !os.IsNotExist(err) {
		t.Fatalf("a refused download left a folder: %v", err)
	}
}

func TestBunFallsBackToTheUsersWhenTheDownloadFails(t *testing.T) {
	user, err := bunPath()
	if err != nil {
		t.Skip("no user Bun on this machine")
	}
	fakeRelease(t, "fake")
	bunReleases = "http://127.0.0.1:1" // nothing listens

	path, err := (&Bun{Dir: t.TempDir()}).Path(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if path != user {
		t.Fatalf("path = %q, want the user's %q", path, user)
	}
}

func TestNilBunIsTheUsers(t *testing.T) {
	user, err := bunPath()
	if err != nil {
		t.Skip("no user Bun on this machine")
	}
	var b *Bun
	if path, err := b.Path(context.Background()); err != nil || path != user {
		t.Fatalf("path = %q, %v; want %q", path, err, user)
	}
}

func TestBunAsset(t *testing.T) {
	cases := []struct {
		goos, goarch string
		musl         bool
		want         string
		ok           bool
	}{
		{"darwin", "arm64", false, "bun-darwin-aarch64", true},
		{"darwin", "amd64", false, "bun-darwin-x64-baseline", true},
		{"linux", "arm64", false, "bun-linux-aarch64", true},
		{"linux", "arm64", true, "bun-linux-aarch64-musl", true},
		{"linux", "amd64", false, "bun-linux-x64-baseline", true},
		{"linux", "amd64", true, "bun-linux-x64-musl-baseline", true},
		{"windows", "amd64", false, "bun-windows-x64-baseline", true},
		{"windows", "arm64", false, "bun-windows-aarch64", true},
		{"linux", "386", false, "", false},
	}
	for _, c := range cases {
		got, ok := bunAsset(c.goos, c.goarch, c.musl)
		if ok != c.ok || (ok && got != c.want) {
			t.Errorf("bunAsset(%s, %s, %v) = %q, %v; want %q, %v", c.goos, c.goarch, c.musl, got, ok, c.want, c.ok)
		}
	}
}

// TestBunRealDownload fetches the real release and runs it. It needs the
// network, so it runs only with REPOGO_TEST_BUN_DOWNLOAD=1.
func TestBunRealDownload(t *testing.T) {
	if os.Getenv("REPOGO_TEST_BUN_DOWNLOAD") == "" {
		t.Skip("set REPOGO_TEST_BUN_DOWNLOAD=1 to download Bun")
	}
	path, err := (&Bun{Dir: t.TempDir()}).ensure(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(path, "--version").Output()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(out)); got != BunVersion {
		t.Fatalf("version = %q, want %q", got, BunVersion)
	}
}
