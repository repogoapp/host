package capture

import (
	"bytes"
	"image/jpeg"
	"testing"
)

// fakeScreen is a w×h BGRA framebuffer, its left half red and right half blue.
func fakeScreen(w, h int) []byte {
	pixels := make([]byte, w*h*4)
	for y := range h {
		for x := range w {
			at := (y*w + x) * 4
			if x < w/2 {
				pixels[at+2] = 0xff
			} else {
				pixels[at] = 0xff
			}
			pixels[at+3] = 0xff
		}
	}
	return pixels
}

func TestStillJPEGHalvesToTheAskedSize(t *testing.T) {
	shot, err := StillJPEG(fakeScreen(1920, 1080), 1920, 1080, 480)
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(shot))
	if err != nil {
		t.Fatal(err)
	}
	// Halved while the longer side is at least twice 480: 1920, 960, then 480.
	if size := img.Bounds().Size(); size.X != 480 || size.Y != 270 {
		t.Fatalf("size %v, want 480x270", size)
	}
	r, _, b, _ := img.At(50, 135).RGBA()
	if r>>8 < 200 || b>>8 > 60 {
		t.Fatalf("left half isn't red: r %d b %d", r>>8, b>>8)
	}
	r, _, b, _ = img.At(430, 135).RGBA()
	if b>>8 < 200 || r>>8 > 60 {
		t.Fatalf("right half isn't blue: r %d b %d", r>>8, b>>8)
	}
}

func TestStillJPEGKeepsTheWholeScreenWithNoSize(t *testing.T) {
	shot, err := StillJPEG(fakeScreen(64, 32), 64, 32, 0)
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(shot))
	if err != nil {
		t.Fatal(err)
	}
	if size := img.Bounds().Size(); size.X != 64 || size.Y != 32 {
		t.Fatalf("size %v, want 64x32", size)
	}
}

func TestStillJPEGWantsAScreen(t *testing.T) {
	if _, err := StillJPEG(nil, 0, 0, 480); err == nil {
		t.Fatal("a still of no screen")
	}
}
