//go:build darwin && arm64

package swiftpreview

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/proctree"
	"github.com/repogoapp/host/internal/syscmd"
)

var (
	//go:embed Extract.swift
	extractor []byte
	//go:embed Harness.swift
	harness []byte
	//go:embed Info.plist
	plist []byte
)

type toolchain struct {
	compiler, sdk, support, libraries string
	version                           time.Time
}

// The service serializes renders. Keep only the last executable, in memory,
// so changing the selection or canvas needs just a fresh process.
type renderer struct {
	tools  toolchain
	source [32]byte
	binary []byte
}

func Supported(ctx context.Context) bool {
	_, err := selected(ctx)
	return err == nil
}

func System() Renderer { return (&renderer{}).render }

func selected(ctx context.Context) (toolchain, error) {
	var t toolchain
	find := func(args ...string) string {
		out, _ := syscmd.Output(ctx, 3*time.Second, "/usr/bin/xcrun", args...)
		return strings.TrimSpace(out)
	}
	var sdk string
	var lookups sync.WaitGroup
	lookups.Go(func() { t.compiler = find("--find", "swiftc") })
	lookups.Go(func() { sdk = find("--sdk", "macosx", "--show-sdk-path") })
	lookups.Wait()
	if !filepath.IsAbs(t.compiler) || !filepath.IsAbs(sdk) {
		return t, unavailable.Errorf("select a full Xcode installation")
	}
	t.sdk = sdk
	t.support = filepath.Join(sdk, "System/iOSSupport")
	t.libraries = filepath.Join(filepath.Dir(t.compiler), "../lib/swift/host")
	for _, path := range []string{filepath.Join(t.support, "System/Library/Frameworks/UIKit.framework"), filepath.Join(t.libraries, "SwiftParser.swiftmodule")} {
		if _, err := os.Stat(path); err != nil {
			return t, unavailable.Errorf("selected Xcode lacks %s", filepath.Base(path))
		}
	}
	info, err := os.Stat(t.compiler)
	if err != nil {
		return t, unavailable.Errorf("cannot find swiftc")
	}
	t.version = info.ModTime()
	return t, nil
}

func (r *renderer) render(ctx context.Context, source []byte, p RenderSwiftUIParams) (RenderSwiftUIResult, error) {
	var zero RenderSwiftUIResult
	tools, err := selected(ctx)
	if err != nil {
		return zero, err
	}
	dir, err := os.MkdirTemp("", "repogo-swiftui-")
	if err != nil {
		return zero, err
	}
	defer os.RemoveAll(dir)
	app := filepath.Join(dir, "Capture.app/Contents")
	exe := filepath.Join(app, "MacOS/Capture")
	if err := os.MkdirAll(filepath.Dir(exe), 0700); err != nil {
		return zero, err
	}
	if err := os.WriteFile(filepath.Join(app, "Info.plist"), plist, 0600); err != nil {
		return zero, err
	}

	hash := sha256.Sum256(source)
	if r.binary != nil && hash == r.source && tools == r.tools {
		if err := os.WriteFile(exe, r.binary, 0700); err != nil {
			return zero, err
		}
	} else {
		if err := tools.build(ctx, dir, source, exe); err != nil {
			return zero, err
		}
		binary, err := readOutput(exe, 16<<20)
		if err != nil {
			return zero, err
		}
		r.tools, r.source, r.binary = tools, hash, binary
	}
	render, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := run(render, dir, exe, strconv.Itoa(p.PreviewIndex), strconv.Itoa(p.Width), strconv.Itoa(p.Height), p.Appearance); err != nil {
		return zero, unavailable.Errorf("render failed: %v", err)
	}
	return capture(dir, p)
}

func (t toolchain) build(ctx context.Context, dir string, source []byte, exe string) error {
	for name, data := range map[string][]byte{"Input.swift": source, "Extract.swift": extractor, "Harness.swift": harness} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			return err
		}
	}
	swift := filepath.Join(filepath.Dir(t.compiler), "swift")
	err := run(ctx, dir, swift, "-I", t.libraries, "-L", t.libraries, "-lSwiftParser", "-lSwiftSyntax",
		"Extract.swift", "Input.swift", "Views.swift")
	if err != nil {
		return unavailable.Errorf("extract previews: %v", err)
	}
	err = run(ctx, dir, t.compiler, "-sdk", t.sdk, "-parse-as-library", "-package-name", "Preview", "-D", "DEBUG", "-target", "arm64-apple-ios18.0-macabi",
		"-F", filepath.Join(t.support, "System/Library/Frameworks"), "-I", filepath.Join(t.support, "usr/include"),
		"-L", filepath.Join(t.support, "usr/lib"), "Views.swift", "Harness.swift", "-o", exe)
	if err != nil {
		return invalid.Errorf("compile failed: %v", err)
	}
	return nil
}

func capture(dir string, p RenderSwiftUIParams) (RenderSwiftUIResult, error) {
	var result RenderSwiftUIResult
	names, err := readOutput(filepath.Join(dir, "names.json"), 64<<10)
	if err != nil {
		return result, err
	}
	if err := json.Unmarshal(names, &result.Previews); err != nil {
		return result, unavailable.Errorf("invalid preview names")
	}
	if len(result.Previews) == 0 {
		return result, invalid.Errorf("no active SwiftUI preview or default view")
	}
	if p.PreviewIndex >= len(result.Previews) {
		return result, invalid.Errorf("preview_index must be below %d", len(result.Previews))
	}
	// Leave room for base64 and the envelope in the 8 MiB RPC message.
	data, err := readOutput(filepath.Join(dir, "view.png"), 5<<20)
	if err != nil {
		return result, err
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width != p.Width*2 || cfg.Height != p.Height*2 {
		return result, unavailable.Errorf("invalid preview PNG")
	}
	result.Image, result.Width, result.Height, result.Scale = data, cfg.Width, cfg.Height, 2
	return result, nil
}

func readOutput(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return nil, unavailable.Errorf("missing %s", filepath.Base(path))
	}
	if info.Size() > limit {
		return nil, unavailable.Errorf("%s exceeds %d bytes", filepath.Base(path), limit)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if int64(len(data)) > limit {
		return nil, unavailable.Errorf("%s too large", filepath.Base(path))
	}
	return data, err
}

type diagnostics struct{ buf bytes.Buffer }

func (d *diagnostics) Write(b []byte) (int, error) {
	n := min(len(b), (16<<10)-d.buf.Len())
	d.buf.Write(b[:n])
	return len(b), nil
}

func run(ctx context.Context, dir, program string, args ...string) error {
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin"}
	for _, key := range []string{"HOME", "TMPDIR", "DEVELOPER_DIR", "USER", "LOGNAME"} {
		if v, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+v)
		}
	}
	var output diagnostics
	cmd.Stderr = &output
	cmd.WaitDelay = time.Second
	proctree.Own(cmd)
	proctree.KillOnCancel(cmd)
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(strings.ReplaceAll(output.buf.String(), dir+"/", "")))
	}
	return nil
}
