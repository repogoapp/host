// Package swiftpreview renders saved, standalone SwiftUI views as PNGs.
package swiftpreview

import (
	"context"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/files"
)

type RenderSwiftUIParams struct {
	Path         string `json:"path" doc:"Project folder. Rendering runs trusted project code on the Mac."`
	File         string `json:"file" doc:"Saved, standalone .swift file relative to the project"`
	PreviewIndex int    `json:"preview_index" doc:"Zero-based index among active previews, default 0"`
	Appearance   string `json:"appearance" doc:"light (default) or dark"`
	Width        int    `json:"width" doc:"Width in points, default 402"`
	Height       int    `json:"height" doc:"Height in points, default 874"`
}

type RenderSwiftUIResult struct {
	Image      []byte   `json:"image" wire:"array" doc:"Mac Catalyst PNG"`
	Width      int      `json:"width" doc:"Pixels"`
	Height     int      `json:"height" doc:"Pixels"`
	Scale      int      `json:"scale"`
	Previews   []string `json:"previews" wire:"array"`
	DurationMS int64    `json:"duration_ms"`
}

var (
	invalid     = errkind.New(errkind.Invalid, "SwiftUI preview")
	unavailable = errkind.New(errkind.Unavailable, "SwiftUI preview")
)

type Renderer func(context.Context, []byte, RenderSwiftUIParams) (RenderSwiftUIResult, error)

type Service struct {
	files  *files.Service
	render Renderer
	slot   chan struct{}
}

func New(f *files.Service, render Renderer) *Service {
	return &Service{files: f, render: render, slot: make(chan struct{}, 1)}
}

// Render compiles only the bytes read through the project's file service.
// A queued request reads after acquiring the slot to see intervening saves.
func (s *Service) Render(ctx context.Context, p RenderSwiftUIParams) (RenderSwiftUIResult, error) {
	var zero RenderSwiftUIResult
	if p.Path == "" || !filepath.IsLocal(p.File) || !strings.EqualFold(filepath.Ext(p.File), ".swift") {
		return zero, invalid.Errorf("expected a project and a relative .swift file")
	}
	if p.Width == 0 {
		p.Width = 402
	}
	if p.Height == 0 {
		p.Height = 874
	}
	if p.Appearance == "" {
		p.Appearance = "light"
	}
	if p.Width < 1 || p.Width > 2048 || p.Height < 1 || p.Height > 2048 {
		return zero, invalid.Errorf("width and height must be 1–2048 points")
	}
	if p.PreviewIndex < 0 || (p.Appearance != "light" && p.Appearance != "dark") {
		return zero, invalid.Errorf("expected a nonnegative preview_index and light or dark appearance")
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	select {
	case s.slot <- struct{}{}:
		defer func() { <-s.slot }()
	case <-ctx.Done():
		return zero, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	dir, err := s.files.Contain(p.Path)
	if err != nil {
		return zero, err
	}
	file, err := s.files.ReadIn(filepath.Join(dir, p.File), files.Scope{Within: dir, Extensions: []string{"swift"}})
	if err != nil {
		return zero, err
	}
	if file.Binary || !utf8.Valid(file.Content) || len(file.Content) > 1<<20 {
		return zero, invalid.Errorf("expected UTF-8 source up to 1 MiB")
	}
	result, err := s.render(ctx, file.Content, p)
	if ctx.Err() != nil {
		return zero, ctx.Err()
	}
	if err != nil {
		return zero, err
	}
	result.DurationMS = time.Since(start).Milliseconds()
	return result, nil
}
