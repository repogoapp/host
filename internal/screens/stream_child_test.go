package screens

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/screens/capture"
	"github.com/repogoapp/host/internal/testwait"
)

// TestMain lets the test binary stand in for a capture child: run as
// `test-child <file>`, it sends a frame, then copies its input to file until
// that ends; as `test-refused <file>`, it does the same with no frame.
func TestMain(m *testing.M) {
	if len(os.Args) == 3 && (os.Args[1] == "test-child" || os.Args[1] == "test-refused") {
		f, err := os.Create(os.Args[2])
		if err != nil {
			os.Exit(1)
		}
		if os.Args[1] == "test-child" {
			os.Stdout.Write([]byte{0, 0, 0, 5, 'f', 'r', 'a', 'm', 'e'})
		}
		io.Copy(f, os.Stdin)
		f.Close()
		os.Exit(0)
	}
	// `test-stalls <file>`: the first run's encoder stalls; a later one
	// sends one frame and waits for its input to end. file counts the runs.
	if len(os.Args) == 3 && os.Args[1] == "test-stalls" {
		runs, _ := os.ReadFile(os.Args[2])
		os.WriteFile(os.Args[2], append(runs, '.'), 0o600)
		if len(runs) == 0 {
			os.Exit(capture.ExitEncoderStalled)
		}
		os.Stdout.Write([]byte{0, 0, 0, 5, 'f', 'r', 'a', 'm', 'e'})
		io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	if len(os.Args) >= 4 && os.Args[1] == "simcap" && os.Args[3] == "input" {
		fakeSimInput(os.Args[2])
	}
	if len(os.Args) >= 2 && (os.Args[1] == "simcap" || os.Args[1] == "screencap") {
		fakeSwitchVideo(os.Args[1])
	}
	// `test-args <file> …`: writes down everything it was started with.
	if len(os.Args) >= 3 && os.Args[1] == "test-args" {
		os.WriteFile(os.Args[2], []byte(strings.Join(os.Args[3:], " ")), 0o600)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// A simulator's or emulator's child is told where to hand its surface, and none once
// the app has asked for video.
func TestStreamChildSharesASimulatorsSurface(t *testing.T) {
	const to = "app.repogo.surface.1/view"
	for _, c := range []struct {
		name  string
		kind  Kind
		share string
		want  string
	}{
		{"a simulator", KindSimulator, to, "share=" + to},
		{"a simulator, as video", KindSimulator, "", ""},
		{"an emulator", KindEmulator, to, "share=" + to},
		{"a display", KindDisplay, to, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctl, _ := testController(Screen{ID: "1", Kind: c.kind, Platform: PlatformIOS})
			path := filepath.Join(t.TempDir(), "args")
			q := newInputQueue()
			q.share.Store(c.share)
			_ = streamChild(t.Context(), ctl, func([]byte) error { return nil }, nil, q, []string{"test-args", path}, nil)
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != c.want {
				t.Errorf("started with %q, want %q", got, c.want)
			}
		})
	}
}

// A view that ends with a key and a button held releases both, and the
// child is left running long enough to take the release.
func TestStreamChildReleasesWhatIsHeldBeforeTheChildGoes(t *testing.T) {
	c, _ := testController(Screen{ID: DisplayID, Kind: KindDisplay, Platform: PlatformMacOS})
	path := filepath.Join(t.TempDir(), "lines")
	q := newInputQueue()
	q.push(item{device: capture.Input{Key: &capture.Key{Keysym: 'a', Down: true}}})
	q.push(item{device: capture.Input{Pointer: &capture.Pointer{X: 0.5, Y: 0.5, Buttons: 1}}})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- streamChild(ctx, c, func([]byte) error { return nil }, nil, q, []string{"test-child", path}, nil)
	}()
	testwait.For(t, "the child to take the input", func() bool {
		b, _ := os.ReadFile(path)
		return strings.Contains(string(b), `"pointer"`)
	})
	// The socket closing ends the stream's context with the input still open.
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("streamChild = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("streamChild never returned")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got []capture.Input
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var in capture.Input
		if err := json.Unmarshal([]byte(line), &in); err != nil {
			t.Fatalf("line %q: %v", line, err)
		}
		got = append(got, in)
	}
	if len(got) != 4 || got[2].Key == nil || got[2].Key.Keysym != 'a' || got[2].Key.Down ||
		got[3].Pointer == nil || got[3].Pointer.Buttons != 0 {
		t.Fatalf("the child took %s, want the key and the button released at the end", b)
	}
}

// Past its bound the queue drops the cursor's moves, never a pointer that
// presses or lets go of a button.
func TestInputQueueKeepsButtonChangesPastItsBound(t *testing.T) {
	q := newInputQueue()
	key := item{device: capture.Input{Key: &capture.Key{Keysym: 'a', Down: true}}}
	pointer := func(x float64, buttons byte) item {
		return item{device: capture.Input{Pointer: &capture.Pointer{X: x, Buttons: buttons}}}
	}
	for range maxQueued {
		q.push(key)
	}
	q.push(pointer(0.1, 0)) // a move: dropped
	q.push(pointer(0.2, 1)) // the press
	q.push(key)
	q.push(pointer(0.3, 1)) // a drag: dropped
	q.push(pointer(0.4, 0)) // the release
	q.close()
	var got []capture.Pointer
	for {
		it, ok := q.next(t.Context())
		if !ok {
			break
		}
		if p := it.device.Pointer; p != nil {
			got = append(got, *p)
		}
	}
	if len(got) != 2 || got[0] != (capture.Pointer{X: 0.2, Buttons: 1}) || got[1] != (capture.Pointer{X: 0.4}) {
		t.Fatalf("pointers %+v, want the press and the release", got)
	}
}

// A recorder started again goes on counting where the last one stopped.
func TestPumpKeepsTheSequenceAcrossRuns(t *testing.T) {
	c, _ := testController(Screen{Kind: KindEmulator, Platform: PlatformAndroid})
	path := filepath.Join(t.TempDir(), "h264")
	// The P frame closes the keyframe; it stays open itself when the run ends.
	if err := os.WriteFile(path, annexB(sps, pps, idr, pframe), 0o644); err != nil {
		t.Fatal(err)
	}
	var sequences []uint32
	framed := &framer{c: c, send: func(b []byte) error {
		sequences = append(sequences, binary.BigEndian.Uint32(b[4:]))
		return nil
	}}
	for range 2 {
		if err := pump(t.Context(), exec.Command("cat", path), framed); err != nil {
			t.Fatal(err)
		}
	}
	if len(sequences) != 2 || sequences[0] != 0 || sequences[1] != 1 {
		t.Fatalf("sequences %v, want 0 then 1", sequences)
	}
}

// A boot and a shutdown of one screen take turns; another screen's go ahead.
func TestTransitionsTakeTurnsPerScreen(t *testing.T) {
	set := transitionSet{m: map[string]ScreenState{}, turns: map[string]chan struct{}{}}
	end, err := set.begin(t.Context(), "A")
	if err != nil {
		t.Fatal(err)
	}
	if other, err := set.begin(t.Context(), "B"); err != nil {
		t.Fatal(err)
	} else {
		other()
	}
	waited, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if _, err := set.begin(waited, "A"); err == nil {
		t.Fatal("a second transition began while the first ran")
	}
	end()
	if end, err = set.begin(t.Context(), "A"); err != nil {
		t.Fatalf("after the first ended: %v", err)
	}
	end()
}

// A screenshot no quality fits is made smaller until it does.
func TestAsJPEGShrinksToTheLimit(t *testing.T) {
	noise := image.NewRGBA(image.Rect(0, 0, 256, 256))
	for i := range noise.Pix {
		noise.Pix[i] = byte(rand.IntN(256))
	}
	var shot bytes.Buffer
	if err := png.Encode(&shot, noise); err != nil {
		t.Fatal(err)
	}
	const limit = 4 << 10
	out, err := asJPEG(shot.Bytes(), limit)
	if err != nil || len(out) == 0 || len(out) > limit {
		t.Fatalf("asJPEG = %d bytes, %v; want at most %d", len(out), err, limit)
	}
	img, _, err := image.Decode(bytes.NewReader(out))
	if err != nil || img.Bounds().Dx() >= 256 {
		t.Fatalf("decoded %v, %v; want a smaller picture", img.Bounds(), err)
	}
}

// A child whose video encoder stalled is started again, and the view gets
// the new one's frames: one stall costs a moment, not the stream.
func TestStreamChildStartsAgainWhenTheEncoderStalls(t *testing.T) {
	c, _ := testController(Screen{ID: DisplayID, Kind: KindDisplay, Platform: PlatformMacOS})
	runs := filepath.Join(t.TempDir(), "runs")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	frames := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- streamChild(ctx, c, func(b []byte) error {
			frames <- string(b)
			return nil
		}, nil, newInputQueue(), []string{"test-stalls", runs}, nil)
	}()
	select {
	case frame := <-frames:
		if frame != "frame" {
			t.Fatalf("frame = %q", frame)
		}
	case err := <-done:
		t.Fatalf("streamChild ended before a frame: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("no frame from the second child")
	}
	if b, _ := os.ReadFile(runs); len(b) != 2 {
		t.Fatalf("children started = %d, want 2", len(b))
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("streamChild = %v", err)
	}
}

// A child that keeps stalling ends the stream with why, after the restarts.
func TestStreamChildGivesUpOnAnEncoderThatKeepsStalling(t *testing.T) {
	c, _ := testController(Screen{ID: DisplayID, Kind: KindDisplay, Platform: PlatformMacOS})
	// Every run reads /dev/null as no runs before it, so every run stalls.
	err := streamChild(t.Context(), c, func([]byte) error { return nil }, nil, newInputQueue(),
		[]string{"test-stalls", os.DevNull}, nil)
	if !errors.Is(err, errEncoderStalled) {
		t.Fatalf("streamChild = %v, want errEncoderStalled", err)
	}
}

// Nothing the phone does reaches a Mac before its first frame, which is what
// proves the password: not its input, nor what the host does for it.
func TestAMacTakesNoInputBeforeItsFirstFrame(t *testing.T) {
	c, _ := testController(Screen{ID: DisplayID, Kind: KindDisplay, Platform: PlatformMacOS})
	path := filepath.Join(t.TempDir(), "lines")
	q := newInputQueue()
	var swiped atomic.Bool
	q.push(item{host: func(context.Context, func(capture.Input) error) error {
		swiped.Store(true)
		return nil
	}})
	q.push(item{device: capture.Input{Key: &capture.Key{Keysym: 'a', Down: true}}})
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	_ = streamChild(ctx, c, func([]byte) error { return nil }, nil, q, []string{"test-refused", path}, []byte("password"))
	if b, _ := os.ReadFile(path); swiped.Load() || string(b) != "password\n" {
		t.Fatalf("before a frame, the host acted: %v, and the child took %q", swiped.Load(), b)
	}
}
