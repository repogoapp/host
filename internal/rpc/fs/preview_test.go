package fs_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image/png"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/files"
	"github.com/repogoapp/host/internal/rpc"
	fsrpc "github.com/repogoapp/host/internal/rpc/fs"
	"github.com/repogoapp/host/internal/swiftpreview"
)

func previewRouter(root string, render swiftpreview.Renderer) *rpc.Router {
	f := files.New(files.Config{Roots: roots{root}})
	r := rpc.New(slog.New(slog.DiscardHandler))
	fsrpc.Register(r, fsrpc.Deps{Files: f, SwiftPreview: swiftpreview.New(f, render)})
	return r
}

func TestPreviewAccess(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "View.swift"), []byte("source"), 0600); err != nil {
		t.Fatal(err)
	}
	params, _ := json.Marshal(swiftpreview.RenderSwiftUIParams{Path: root, File: "View.swift"})
	called := false
	r := previewRouter(root, func(context.Context, []byte, swiftpreview.RenderSwiftUIParams) (swiftpreview.RenderSwiftUIResult, error) {
		called = true
		return swiftpreview.RenderSwiftUIResult{}, nil
	})
	for _, caller := range []rpc.Caller{{Plugin: "viewer"}, {Agent: &rpc.AgentCaller{}}, {Scope: rpc.ScopeToken}} {
		if _, err := r.Call(t.Context(), caller, "fs.render_swiftui", params); err == nil {
			t.Fatalf("caller %+v: %v", caller, err)
		}
	}
	if called {
		t.Fatal("tool reached renderer")
	}
}

func TestRenderSwiftUI(t *testing.T) {
	if !swiftpreview.Supported(t.Context()) {
		t.Skip("requires Xcode on Apple silicon")
	}
	dir := t.TempDir()
	r := previewRouter(dir, swiftpreview.System())
	save := func(source string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, "Sample.swift"), []byte(source), 0600); err != nil {
			t.Fatal(err)
		}
	}
	save(`import SwiftUI
// #Preview("comment") { Text("ignored") }
private struct Sample: View {
    @Environment(\.colorScheme) var scheme
    var body: some View { scheme == .dark ? Color.black : Color.white }
}
#if DEBUG
#Preview("Light or Dark") {
    Sample()
}
#if os(macOS)
#Preview("Mac") { Text("unavailable") }
#else
#Preview("Second") {
    ZStack { Color.red; Text("a } brace").hidden() }
}
#endif
#endif`)
	call := func(index int, appearance string) (swiftpreview.RenderSwiftUIResult, error) {
		t.Helper()
		params, _ := json.Marshal(swiftpreview.RenderSwiftUIParams{Path: dir, File: "Sample.swift", PreviewIndex: index, Width: 122, Height: 96, Appearance: appearance})
		data, err := r.Call(t.Context(), rpc.Caller{Scope: rpc.ScopeRemote}, "fs.render_swiftui", params)
		var out swiftpreview.RenderSwiftUIResult
		if err == nil {
			err = json.Unmarshal(data, &out)
		}
		return out, err
	}
	for _, tc := range []struct {
		index      int
		appearance string
		white      bool
	}{{0, "light", true}, {0, "dark", false}, {1, "light", false}} {
		out, err := call(tc.index, tc.appearance)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("preview %d %s, %d ms", tc.index, tc.appearance, out.DurationMS)
		if !slices.Equal(out.Previews, []string{"Light or Dark", "Second"}) || out.Width != 244 || out.Height != 192 || out.Scale != 2 {
			t.Fatalf("bad metadata: %v %dx%d at %d", out.Previews, out.Width, out.Height, out.Scale)
		}
		img, err := png.Decode(bytes.NewReader(out.Image))
		if err != nil {
			t.Fatal(err)
		}
		red, green, blue, alpha := img.At(120, 90).RGBA()
		if (green > 32000) != tc.white || (blue > 32000) != tc.white || (red > 32000) != (tc.white || tc.index == 1) || alpha != 65535 {
			t.Fatalf("wrong color: %v", img.At(120, 90))
		}
	}
	if _, err := call(2, ""); !errors.Is(err, rpc.ErrInvalidParams) {
		t.Fatalf("bad index: %v", err)
	}
	save(`import SwiftUI
#if os(macOS)
struct Missing: View { var body: some View { Color.blue } }
#endif
struct NeedsValue: View { let x: Int; var body: some View { Color.black } }
struct Other: View { var body: some View { Color.green } }`)
	if out, err := call(0, ""); err != nil || !slices.Equal(out.Previews, []string{"Other"}) {
		t.Fatalf("edit: %v %v", out.Previews, err)
	}
	save("import SwiftUI\n#Preview { UnknownView() }")
	if _, err := call(0, ""); !errors.Is(err, rpc.ErrInvalidParams) || !strings.Contains(err.Error(), "UnknownView") {
		t.Fatalf("compiler error: %v", err)
	}
}
