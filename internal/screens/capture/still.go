package capture

import (
	"bytes"
	"errors"
	"image"
	"image/jpeg"
)

// StillJPEG is a screen's BGRA pixels, Width*4 bytes a row, as a JPEG:
// halved while its longer side is at least twice maxSize (0 keeps it
// whole), each pixel the average of the block it stands for.
func StillJPEG(bgra []byte, w, h, maxSize int) ([]byte, error) {
	if w <= 0 || h <= 0 || len(bgra) < w*h*4 {
		return nil, errors.New("no screen to take a still of")
	}
	step := 1
	for maxSize > 0 && max(w, h)/step >= 2*maxSize {
		step *= 2
	}
	out := image.NewRGBA(image.Rect(0, 0, max(1, w/step), max(1, h/step)))
	n := step * step
	for y := range out.Rect.Dy() {
		for x := range out.Rect.Dx() {
			var b, g, r int
			for dy := range step {
				row := ((y*step+dy)*w + x*step) * 4
				for dx := range step {
					at := row + dx*4
					b += int(bgra[at])
					g += int(bgra[at+1])
					r += int(bgra[at+2])
				}
			}
			i := out.PixOffset(x, y)
			out.Pix[i], out.Pix[i+1], out.Pix[i+2], out.Pix[i+3] = byte(r/n), byte(g/n), byte(b/n), 0xff
		}
	}
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, out, &jpeg.Options{Quality: 70}); err != nil {
		return nil, err
	}
	return jpg.Bytes(), nil
}
