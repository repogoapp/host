package files

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"io"
	"math"
)

// maxParts bounds the segments, boxes or elements read at one level of a file,
// so a crafted one can't keep a read going.
const maxParts = 1000

// pixelSize is an image's or video's width and height as it is drawn, read
// from its header alone; the format is told by its first bytes, not its name.
// 0, 0 for anything else.
func pixelSize(r io.ReaderAt, size int64) (width, height int) {
	head := make([]byte, 32)
	n, _ := r.ReadAt(head, 0)
	if n < 30 { // the longest fixed header read here, WebP's
		return 0, 0
	}
	be, le := binary.BigEndian, binary.LittleEndian
	switch {
	case bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")):
		width, height = int(be.Uint32(head[16:])), int(be.Uint32(head[20:]))
	case bytes.HasPrefix(head, []byte("GIF8")):
		width, height = int(le.Uint16(head[6:])), int(le.Uint16(head[8:]))
	case bytes.HasPrefix(head, []byte{0xff, 0xd8}):
		var orientation int
		width, height, orientation = jpegHeader(r)
		if orientation >= 5 {
			width, height = height, width
		}
	case string(head[:4]) == "RIFF" && string(head[8:12]) == "WEBP":
		width, height = webpSize(head)
	case string(head[4:8]) == "ftyp", string(head[4:8]) == "moov", string(head[4:8]) == "wide":
		width, height = movieSize(r, size)
	case bytes.HasPrefix(head, []byte{0x1a, 0x45, 0xdf, 0xa3}):
		width, height = webmSize(r, size)
	}
	if width <= 0 || height <= 0 || width > math.MaxInt32 || height > math.MaxInt32 {
		return 0, 0
	}
	return width, height
}

// JPEGOrientation is how a JPEG's stored picture is turned to be drawn, EXIF's 1
// to 8: 1 when it says nothing, as for any other format.
func JPEGOrientation(r io.ReaderAt) int {
	_, _, orientation := jpegHeader(r)
	return max(orientation, 1)
}

// jpegHeader walks the segments to the frame header, noting on the way the EXIF
// orientation, 0 without one: a phone's portrait photo is stored on its side.
func jpegHeader(r io.ReaderAt) (width, height, orientation int) {
	offset := int64(2)
	for range maxParts {
		var b [9]byte
		n, _ := r.ReadAt(b[:], offset)
		if n < 4 || b[0] != 0xff {
			return 0, 0, orientation
		}
		marker := b[1]
		if marker == 0xff { // padding
			offset++
			continue
		}
		length := int64(binary.BigEndian.Uint16(b[2:]))
		switch {
		case marker == 0xe1:
			exif := make([]byte, length)
			read, _ := r.ReadAt(exif, offset+4)
			orientation = cmp.Or(orientation, exifOrientation(exif[:read]))
		case marker >= 0xc0 && marker <= 0xcf && marker != 0xc4 && marker != 0xc8 && marker != 0xcc:
			if n < len(b) {
				return 0, 0, orientation
			}
			return int(binary.BigEndian.Uint16(b[7:])), int(binary.BigEndian.Uint16(b[5:])), orientation
		case marker == 0xda || marker == 0xd9:
			return 0, 0, orientation
		}
		offset += 2 + length
	}
	return 0, 0, orientation
}

// exifOrientation is an EXIF segment's orientation, 5 and up swapping width and
// height; 0 when it has none.
func exifOrientation(b []byte) int {
	tiff, ok := bytes.CutPrefix(b, []byte("Exif\x00\x00"))
	if !ok || len(tiff) < 8 {
		return 0
	}
	var order binary.ByteOrder = binary.BigEndian
	if tiff[0] == 'I' {
		order = binary.LittleEndian
	}
	at := int64(order.Uint32(tiff[4:]))
	if at+2 > int64(len(tiff)) {
		return 0
	}
	entries := tiff[at+2:]
	for range order.Uint16(tiff[at:]) {
		if len(entries) < 12 {
			return 0
		}
		if order.Uint16(entries) == 0x0112 {
			if value := int(order.Uint16(entries[8:])); value <= 8 {
				return value
			}
			return 0
		}
		entries = entries[12:]
	}
	return 0
}

func webpSize(head []byte) (int, int) {
	le := binary.LittleEndian
	switch string(head[12:16]) {
	case "VP8 ":
		return int(le.Uint16(head[26:]) & 0x3fff), int(le.Uint16(head[28:]) & 0x3fff)
	case "VP8L":
		bits := le.Uint32(head[21:])
		return int(bits&0x3fff) + 1, int(bits>>14&0x3fff) + 1
	case "VP8X":
		return int(le.Uint32(head[24:])&0xffffff) + 1, int(le.Uint32(head[26:])>>8) + 1
	}
	return 0, 0
}

// part is one box of an MP4 or element of a WebM: its name and where its
// content lies in the file.
type part struct {
	name       uint32
	start, end int64
}

// parts reads the parts between start and end with next, which reads the one
// at an offset, and stops at a part that isn't whole or when each says so.
func parts(start, end int64, next func(offset, end int64) (part, bool), each func(part) bool) {
	for range maxParts {
		if start >= end {
			return
		}
		p, ok := next(start, end)
		if !ok || !each(p) {
			return
		}
		start = p.end
	}
}

const (
	boxMoov = 0x6d6f6f76
	boxTrak = 0x7472616b
	boxTkhd = 0x746b6864
)

// movieSize is the first track of an MP4 or MOV with a picture, turned as its
// matrix says: a phone's upright recording is stored on its side. A sound
// track's header has no size, so it is passed over.
func movieSize(r io.ReaderAt, size int64) (width, height int) {
	next := func(offset, end int64) (part, bool) { return nextBox(r, offset, end) }
	parts(0, size, next, func(moov part) bool {
		if moov.name != boxMoov {
			return true
		}
		parts(moov.start, moov.end, next, func(trak part) bool {
			if trak.name != boxTrak {
				return true
			}
			parts(trak.start, trak.end, next, func(tkhd part) bool {
				if tkhd.name != boxTkhd {
					return true
				}
				width, height = trackSize(r, tkhd)
				return false
			})
			return width == 0 || height == 0
		})
		return false
	})
	return width, height
}

func nextBox(r io.ReaderAt, offset, end int64) (part, bool) {
	var b [16]byte
	n, _ := r.ReadAt(b[:], offset)
	if n < 8 {
		return part{}, false
	}
	header, length := int64(8), int64(binary.BigEndian.Uint32(b[:]))
	switch {
	case length == 1 && n == 16: // the real length follows the name
		header, length = 16, int64(binary.BigEndian.Uint64(b[8:]))
	case length == 0: // to the end
		length = end - offset
	}
	if length < header || length > end-offset {
		return part{}, false
	}
	return part{binary.BigEndian.Uint32(b[4:]), offset + header, offset + length}, true
}

// trackSize reads a track header's width and height, 16.16 fixed point after
// its matrix, whose first cell is 0 when the track is turned a quarter.
func trackSize(r io.ReaderAt, tkhd part) (int, int) {
	b := make([]byte, 96)
	n, _ := r.ReadAt(b[:min(96, tkhd.end-tkhd.start)], tkhd.start)
	matrix := 40
	if b[0] == 1 { // 64-bit times
		matrix = 52
	}
	if n < matrix+44 {
		return 0, 0
	}
	be := binary.BigEndian
	width, height := int(be.Uint32(b[matrix+36:])>>16), int(be.Uint32(b[matrix+40:])>>16)
	if be.Uint32(b[matrix:]) == 0 && be.Uint32(b[matrix+4:]) != 0 {
		return height, width
	}
	return width, height
}

const (
	ebmlSegment = 0x18538067
	ebmlTracks  = 0x1654ae6b
	ebmlTrack   = 0xae
	ebmlVideo   = 0xe0
	ebmlWidth   = 0xb0
	ebmlHeight  = 0xba
)

// webmSize is a WebM's first picture track, as Android's emulator records one.
func webmSize(r io.ReaderAt, size int64) (width, height int) {
	next := func(offset, end int64) (part, bool) { return nextElement(r, offset, end) }
	var each func(part) bool
	each = func(p part) bool {
		switch p.name {
		case ebmlSegment, ebmlTracks, ebmlTrack, ebmlVideo:
			parts(p.start, p.end, next, each)
		case ebmlWidth:
			width = elementUint(r, p)
		case ebmlHeight:
			height = elementUint(r, p)
		}
		return width == 0 || height == 0
	}
	parts(0, size, next, each)
	return width, height
}

// nextElement reads an EBML element: an id and a length, each as long as the
// zero bits it starts with say.
func nextElement(r io.ReaderAt, offset, end int64) (part, bool) {
	var b [12]byte
	n, _ := r.ReadAt(b[:], offset)
	id, idLen := vint(b[:n], false)
	if idLen == 0 || idLen > 4 {
		return part{}, false
	}
	length, lengthLen := vint(b[idLen:n], true)
	if lengthLen == 0 {
		return part{}, false
	}
	start := offset + int64(idLen+lengthLen)
	// All ones is a length the recorder never went back to fill in: to the end.
	if length == 1<<(7*lengthLen)-1 {
		length = uint64(max(end-start, 0))
	}
	if start > end || length > uint64(end-start) {
		return part{}, false
	}
	return part{uint32(id), start, start + int64(length)}, true
}

// vint reads a variable-length number and how many bytes it took, 0 when b
// doesn't hold it; unmark drops the bit that marks its length.
func vint(b []byte, unmark bool) (uint64, int) {
	if len(b) == 0 || b[0] == 0 {
		return 0, 0
	}
	n := 1
	for mark := byte(0x80); b[0]&mark == 0; mark >>= 1 {
		n++
	}
	if len(b) < n {
		return 0, 0
	}
	value := uint64(b[0])
	if unmark {
		value &= 1<<(8-n) - 1
	}
	for _, next := range b[1:n] {
		value = value<<8 | uint64(next)
	}
	return value, n
}

func elementUint(r io.ReaderAt, p part) int {
	var b [4]byte
	n := p.end - p.start
	if n < 1 || n > 4 {
		return 0
	}
	if read, _ := r.ReadAt(b[4-n:], p.start); int64(read) < n {
		return 0
	}
	return int(binary.BigEndian.Uint32(b[:]))
}
