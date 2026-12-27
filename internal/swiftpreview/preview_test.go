package swiftpreview

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/files"
)

func TestRenderScopeAndDefaults(t *testing.T) {
	root, other := t.TempDir(), t.TempDir()
	for _, file := range []string{filepath.Join(root, "View.swift"), filepath.Join(other, "Outside.swift"), filepath.Join(root, "text.txt")} {
		if err := os.WriteFile(file, []byte("source"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	f := files.New(files.Config{Roots: files.StaticRoots{root, other}})
	calls := 0
	s := New(f, func(ctx context.Context, data []byte, p RenderSwiftUIParams) (RenderSwiftUIResult, error) {
		calls++
		if string(data) != "source" || p.Width != 402 || p.Height != 874 || p.Appearance != "light" || p.PreviewIndex != 0 {
			t.Fatalf("unexpected input: %+v %q", p, data)
		}
		return RenderSwiftUIResult{}, nil
	})
	valid := RenderSwiftUIParams{Path: root, File: "View.swift"}
	if _, err := s.Render(t.Context(), valid); err != nil {
		t.Fatal(err)
	}
	for _, p := range []RenderSwiftUIParams{
		{Path: root, File: "../View.swift"}, {Path: root, File: filepath.Join(root, "View.swift")},
		{Path: root, File: "text.txt"}, {Path: root, File: "View.swift", Appearance: "blue"},
		{Path: root, File: "View.swift", Width: -1}, {Path: root, File: "View.swift", Height: 2049},
		{Path: root, File: "View.swift", PreviewIndex: -1},
	} {
		if _, err := s.Render(t.Context(), p); !errors.Is(err, errkind.ErrInvalid) {
			t.Errorf("%+v: %v", p, err)
		}
	}
	if _, err := s.Render(t.Context(), RenderSwiftUIParams{Path: t.TempDir(), File: "View.swift"}); err == nil {
		t.Fatal("accepted unknown project")
	}
	for _, target := range []string{filepath.Join(other, "Outside.swift"), filepath.Join(root, "text.txt")} {
		name := filepath.Base(target) + ".swift"
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Skip(err)
		}
		if _, err := s.Render(t.Context(), RenderSwiftUIParams{Path: root, File: name}); !errors.Is(err, files.ErrOutsideScope) {
			t.Fatalf("link to %s: %v", target, err)
		}
	}
	if calls != 1 {
		t.Errorf("renderer ran %d times", calls)
	}
}

func TestCancelWhileWaitingForRenderer(t *testing.T) {
	s := New(nil, nil)
	s.slot <- struct{}{}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Render(ctx, RenderSwiftUIParams{Path: "project", File: "View.swift"}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}
