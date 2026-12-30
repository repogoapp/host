//go:build !darwin || !cgo

package thumbnail

import (
	"errors"
	"fmt"
	"image"
	_ "image/gif" // decoders image.Decode finds
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp"

	"github.com/repogoapp/host/internal/files"
)

// maxPixels bounds the picture decoded: a small file can claim a huge one.
const maxPixels = 64 << 20

var errNoVideo = errors.New("thumbnail: no video decoder on this system")

func frame(string, moment) (*image.RGBA, error) { return nil, errNoVideo }

func picture(path string) (*image.RGBA, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	config, _, err := image.DecodeConfig(f)
	if err != nil {
		return nil, err
	}
	if config.Width <= 0 || config.Height <= 0 || config.Width > maxPixels/config.Height {
		return nil, fmt.Errorf("thumbnail: %d by %d is too large", config.Width, config.Height)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	img, _, err := image.Decode(f)
	if err != nil {
		return nil, err
	}
	size := img.Bounds().Size()
	scale := min(1, float64(side)/float64(max(size.X, size.Y)))
	small := image.NewRGBA(image.Rect(0, 0,
		max(1, int(float64(size.X)*scale+0.5)), max(1, int(float64(size.Y)*scale+0.5))))
	xdraw.BiLinear.Scale(small, small.Rect, img, img.Bounds(), xdraw.Src, nil)
	return turned(small, files.JPEGOrientation(f)), nil
}

// turned is img as an EXIF orientation says to draw it.
func turned(img *image.RGBA, orientation int) *image.RGBA {
	if orientation <= 1 {
		return img
	}
	w, h := img.Rect.Dx(), img.Rect.Dy()
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	if orientation >= 5 {
		out = image.NewRGBA(image.Rect(0, 0, h, w))
	}
	for y := range h {
		for x := range w {
			to := [...]image.Point{
				2: {w - 1 - x, y}, 3: {w - 1 - x, h - 1 - y}, 4: {x, h - 1 - y},
				5: {y, x}, 6: {h - 1 - y, x}, 7: {h - 1 - y, w - 1 - x}, 8: {y, w - 1 - x},
			}[orientation]
			out.SetRGBA(to.X, to.Y, img.RGBAAt(x, y))
		}
	}
	return out
}
