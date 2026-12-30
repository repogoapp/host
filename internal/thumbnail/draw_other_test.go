//go:build !darwin || !cgo

package thumbnail

import (
	"image"
	"image/color"
	"testing"
)

func TestTurnedDrawsAsStoredOnItsSide(t *testing.T) {
	stored := image.NewRGBA(image.Rect(0, 0, 3, 2))
	stored.Set(0, 0, color.White)
	for orientation, want := range map[int]image.Point{
		1: {0, 0}, 2: {2, 0}, 3: {2, 1}, 4: {0, 1}, 5: {0, 0}, 6: {1, 0}, 7: {1, 2}, 8: {0, 2},
	} {
		got := turned(stored, orientation)
		if size := got.Rect.Size(); (size == image.Pt(2, 3)) != (orientation >= 5) {
			t.Errorf("%d: size %v", orientation, size)
		}
		if got.RGBAAt(want.X, want.Y).R != 255 {
			t.Errorf("%d: the first corner isn't at %v", orientation, want)
		}
	}
}
