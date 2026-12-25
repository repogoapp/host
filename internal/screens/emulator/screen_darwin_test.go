package emulator

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"testing"
)

// image is an Image message of a width by height frame, with pixels in it
// when the emulator doesn't share memory.
func image(width, height int, pixels []byte) []byte {
	m := appendBytes(nil, 1, appendVarint(appendVarint(nil, 3, uint64(width)), 4, uint64(height)))
	if pixels != nil {
		m = appendBytes(m, 4, pixels)
	}
	return m
}

// screenOf serves streamScreenshot with play, given the shared file's path,
// and answers the frames Screen read from an
// emulator of this version.
func screenOf(t *testing.T, version string, play func(path string, send func([]byte))) ([]Frame, error) {
	t.Helper()
	t.Setenv("TMPDIR", t.TempDir())
	protocols := new(http.Protocols)
	protocols.SetUnencryptedHTTP2(true)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request, err := readFrame(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		var handle string
		_ = fields(request, func(num int, _ uint64, transport []byte) {
			if num == 6 {
				_ = fields(transport, func(num int, _ uint64, data []byte) {
					if num == 2 {
						handle = string(data)
					}
				})
			}
		})
		u, err := url.Parse(handle)
		if err != nil || (u.Scheme == "file") != sharesFrames(version) {
			t.Errorf("version %s was asked to share memory at %q", version, handle)
			return
		}
		play(u.Path, func(m []byte) {
			w.Write(frame(m))
			w.(http.Flusher).Flush()
		})
	}))
	server.Config.Protocols = protocols
	server.Start()
	t.Cleanup(server.Close)
	u, _ := url.Parse(server.URL)
	port, _ := strconv.Atoi(u.Port())
	var frames []Frame
	err := Dial(Endpoint{Port: port, Version: version}).Screen(context.Background(), func(f Frame) error {
		f.Pixels = bytes.Clone(f.Pixels)
		frames = append(frames, f)
		return nil
	})
	if left, _ := os.ReadDir(os.TempDir()); len(left) != 0 {
		t.Errorf("left %d files behind", len(left))
	}
	return frames, err
}

func TestScreenReadsSharedMemory(t *testing.T) {
	pixels := []byte{1, 2, 3, 4, 5, 6, 7, 8}
	frames, err := screenOf(t, "37.4.1", func(path string, send func([]byte)) {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("shared file: %v, %v", info, err)
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		send(image(0, 0, nil)) // the display isn't on yet
		f.WriteAt(pixels, 0)
		send(image(2, 1, nil))
	})
	if err != nil || len(frames) != 1 || !bytes.Equal(frames[0].Pixels, pixels) {
		t.Fatalf("frames = %+v, %v", frames, err)
	}
}

// A fold: the emulator says the new size, but writes it only for a new stream.
func TestScreenStartsAgainWhenTheDisplayResizes(t *testing.T) {
	streams := 0
	frames, err := screenOf(t, "37.4.1", func(path string, send func([]byte)) {
		streams++
		if streams == 1 {
			os.WriteFile(path, []byte{1, 1, 1, 1, 1, 1, 1, 1}, 0o600)
			send(image(2, 1, nil))
			send(image(1, 2, nil)) // a turn: as many pixels
			send(image(1, 1, nil))
			return
		}
		os.WriteFile(path, []byte{2, 2, 2, 2}, 0o600)
		send(image(1, 1, nil))
	})
	if err != nil || streams != 2 || len(frames) != 3 || !bytes.Equal(frames[2].Pixels, []byte{2, 2, 2, 2}) {
		t.Fatalf("%d streams, frames = %+v, %v", streams, frames, err)
	}
}

func TestScreenReadsPixelsInMessages(t *testing.T) {
	pixels := []byte{1, 2, 3, 4}
	frames, err := screenOf(t, "37.2.11", func(_ string, send func([]byte)) {
		send(image(1, 1, nil)) // an inactive display: a size, no picture
		send(image(1, 1, pixels))
	})
	if err != nil || len(frames) != 1 || !bytes.Equal(frames[0].Pixels, pixels) {
		t.Fatalf("frames = %+v, %v", frames, err)
	}
}

func TestScreenRefusesFramesPastSharedMemory(t *testing.T) {
	frames, err := screenOf(t, "37.4.1", func(_ string, send func([]byte)) { send(image(8192, 8192, nil)) })
	if err == nil || err == io.EOF || len(frames) != 0 {
		t.Fatalf("frames = %d, %v", len(frames), err)
	}
}

func TestSharesFrames(t *testing.T) {
	for version, want := range map[string]bool{
		"37.4.1": true, "37.4.1.0": true, "37.2.12": true, "38.0.0": true,
		"37.2.11": false, "36.9.99": false, "9.0.0": false, "": false, "unknown": false,
	} {
		if got := sharesFrames(version); got != want {
			t.Errorf("sharesFrames(%q) = %v", version, got)
		}
	}
}
