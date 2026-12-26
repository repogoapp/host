package files_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"

	"github.com/repogoapp/host/internal/files"
)

func put(t *testing.T, path string, content []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
}

func noGit(context.Context, string) ([]string, error) { return nil, errors.New("not a repository") }

func locate(t *testing.T, svc *files.Service, project string, list files.Lister, paths ...string) []files.Located {
	t.Helper()
	result, err := svc.Locate(context.Background(), files.LocateParams{Path: project, Files: paths}, list)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Files) != len(paths) {
		t.Fatalf("%d answers for %d paths", len(result.Files), len(paths))
	}
	return result.Files
}

func TestLocateFindsAPathWrittenFromASubfolder(t *testing.T) {
	svc, root, secret := project(t)
	put(t, filepath.Join(root, "apps/web/src/page.ts"), []byte("web"))
	put(t, filepath.Join(root, "apps/web/index.ts"), []byte("web"))
	put(t, filepath.Join(root, "apps/api/index.ts"), []byte("api"))
	put(t, filepath.Join(root, "apps/web/mypage.ts"), []byte("other"))

	paths := []string{
		"src/main.go", filepath.Join(root, "src/main.go"), "./src/page.ts", filepath.Join(root, "src/page.ts"),
		"index.ts", "gone.ts", "age.ts", "src", "../secrets.txt", secret, "",
	}
	want := []string{
		"src/main.go", "src/main.go", "apps/web/src/page.ts", "apps/web/src/page.ts",
		"", "", "", "", "", "", "",
	}
	for i, got := range locate(t, svc, root, noGit, paths...) {
		if want[i] == "" {
			if got != (files.Located{}) {
				t.Errorf("%q: %+v, want not found", paths[i], got)
			}
			continue
		}
		if !got.Found || got.Path != filepath.Join(root, want[i]) || got.Size == 0 || got.ModTime == 0 {
			t.Errorf("%q: %+v, want %s", paths[i], got, want[i])
		}
	}
}

func TestLocateAsksForNamesOnlyWhenAFileIsMissing(t *testing.T) {
	svc, root, _ := project(t)
	put(t, filepath.Join(root, "web/a.ts"), []byte("a"))
	calls := 0
	// A file deleted since git listed it, and one listed once per side of a merge.
	list := func(context.Context, string) ([]string, error) {
		calls++
		return []string{"old/a.ts", "web/a.ts", "web/a.ts"}, nil
	}
	locate(t, svc, root, list, "src/main.go")
	if calls != 0 {
		t.Errorf("listed the project %d times for a file that is there", calls)
	}
	got := locate(t, svc, root, list, "a.ts", "b.ts")
	if calls != 1 || got[0].Path != filepath.Join(root, "web/a.ts") || got[1].Found {
		t.Errorf("%d listings, %+v", calls, got)
	}
}

func TestLocateRefusesAFolderOutsideTheRootsAndTooManyPaths(t *testing.T) {
	svc, root, secret := project(t)
	outside := files.LocateParams{Path: filepath.Dir(secret), Files: []string{"secrets.txt"}}
	if _, err := svc.Locate(context.Background(), outside, noGit); !errors.Is(err, files.ErrOutsideRoots) {
		t.Errorf("outside the roots: %v", err)
	}
	tooMany := files.LocateParams{Path: root, Files: make([]string, files.MaxLocatePaths+1)}
	if _, err := svc.Locate(context.Background(), tooMany, noGit); !errors.Is(err, files.ErrInvalidOperation) {
		t.Errorf("too many: %v", err)
	}
}

func box(name string, content ...[]byte) []byte {
	body := bytes.Join(content, nil)
	return append(append(binary.BigEndian.AppendUint32(nil, uint32(8+len(body))), name...), body...)
}

// track is a trak whose header says width by height, stored on its side when turned.
func track(width, height uint32, turned bool) []byte {
	head := make([]byte, 84)
	be := binary.BigEndian
	if turned {
		be.PutUint32(head[44:], 0x10000)
	} else {
		be.PutUint32(head[40:], 0x10000)
	}
	be.PutUint32(head[76:], width<<16)
	be.PutUint32(head[80:], height<<16)
	return box("trak", box("tkhd", head))
}

func movie(tracks ...[]byte) []byte {
	return bytes.Join([][]byte{
		box("ftyp", []byte("isom\x00\x00\x00\x00")), box("mdat", make([]byte, 5000)),
		box("moov", append([][]byte{box("mvhd", make([]byte, 100))}, tracks...)...),
	}, nil)
}

func TestLocateMeasuresImagesAndVideos(t *testing.T) {
	svc, root, _ := project(t)
	var asPNG, asJPEG, asGIF bytes.Buffer
	gray := image.NewGray(image.Rect(0, 0, 40, 30))
	if err := errors.Join(png.Encode(&asPNG, gray), jpeg.Encode(&asJPEG, gray, nil), gif.Encode(&asGIF, gray, nil)); err != nil {
		t.Fatal(err)
	}
	exif := []byte("\xff\xe1\x00\x22Exif\x00\x00MM\x00\x2a\x00\x00\x00\x08\x00\x01\x01\x12\x00\x03\x00\x00\x00\x01\x00\x06\x00\x00\x00\x00\x00\x00")
	turnedJPEG := bytes.Join([][]byte{asJPEG.Bytes()[:2], exif, asJPEG.Bytes()[2:]}, nil)
	webp := []byte("RIFF\x00\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x00\x00\x00\x00\x27\x00\x00\x1d\x00\x00\x00\x00")
	// A segment and tracks of unknown length, as a recorder that streams writes them.
	webm := []byte("\x1a\x45\xdf\xa3\x80\x18\x53\x80\x67\x01\xff\xff\xff\xff\xff\xff\xff\x16\x54\xae\x6b\xff\xae\x89\xe0\x87\xb0\x82\x01\x40\xba\x81\xf0")

	cases := []struct {
		name          string
		content       []byte
		width, height int
	}{
		{"a.png", asPNG.Bytes(), 40, 30},
		{"a.jpg", asJPEG.Bytes(), 40, 30},
		{"turned.jpg", turnedJPEG, 30, 40},
		{"a.gif", asGIF.Bytes(), 40, 30},
		{"a.webp", webp, 40, 30},
		{"a.webm", webm, 320, 240},
		{"a.mp4", movie(track(0, 0, false), track(1320, 2868, false)), 1320, 2868},
		{"turned.mov", movie(track(1920, 1080, true)), 1080, 1920},
		{"sound.m4a", movie(track(0, 0, false)), 0, 0},
		{"misnamed.jpg", asPNG.Bytes(), 40, 30},
		{"notes.png", []byte("not a picture at all"), 0, 0},
		{"empty.png", nil, 0, 0},
	}
	for _, c := range cases {
		put(t, filepath.Join(root, "media", c.name), c.content)
		got := locate(t, svc, root, noGit, "media/"+c.name)[0]
		if !got.Found || got.Width != c.width || got.Height != c.height {
			t.Errorf("%s: %+v, want %d by %d", c.name, got, c.width, c.height)
		}
		// A file still being written is cut anywhere: no size, or the right one.
		for cut := 0; cut < len(c.content); cut += 1 + cut/64 {
			put(t, filepath.Join(root, "media", "cut"), c.content[:cut])
			got := locate(t, svc, root, noGit, "media/cut")[0]
			if got.Width != 0 && (got.Width != c.width || got.Height != c.height) {
				t.Errorf("%s cut at %d: %d by %d", c.name, cut, got.Width, got.Height)
			}
		}
	}
}
