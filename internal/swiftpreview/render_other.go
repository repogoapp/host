//go:build !darwin || !arm64

package swiftpreview

import "context"

func Supported(context.Context) bool { return false }

func System() Renderer {
	return func(context.Context, []byte, RenderSwiftUIParams) (RenderSwiftUIResult, error) {
		return RenderSwiftUIResult{}, unavailable.Errorf("requires Apple silicon and Xcode")
	}
}
