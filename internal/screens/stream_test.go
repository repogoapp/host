package screens

import (
	"bytes"
	"context"
	"encoding/binary"
	"log/slog"
	"testing"
	"time"
)

// nalus reads a length-prefixed frame back into its NAL units.
func nalus(t *testing.T, frame []byte) [][]byte {
	t.Helper()
	var out [][]byte
	for len(frame) > 0 {
		if len(frame) < 4 {
			t.Fatalf("short length prefix: % x", frame)
		}
		n := int(binary.BigEndian.Uint32(frame))
		out = append(out, frame[4:4+n])
		frame = frame[4+n:]
	}
	return out
}

var (
	sps    = []byte{0x67, 0x42, 0x00, 0x1f}
	pps    = []byte{0x68, 0xce, 0x3c, 0x80}
	idr    = []byte{0x65, 0x88, 0x84, 0x21} // first slice: top bit of byte 1 set
	slice2 = []byte{0x65, 0x40, 0x11}       // a second slice of the same picture
	pframe = []byte{0x41, 0x9a, 0x02}
)

func annexB(nals ...[]byte) []byte {
	var b []byte
	for i, n := range nals {
		if i%2 == 0 {
			b = append(b, 0, 0, 0, 1)
		} else {
			b = append(b, 0, 0, 1)
		}
		b = append(b, n...)
	}
	return b
}

func TestAccessUnitsGroupSlicesOfOnePicture(t *testing.T) {
	var a accessUnits
	frames := a.write(annexB(sps, pps, idr, slice2, pframe))
	if len(frames) != 1 {
		t.Fatalf("frames = %d, want the keyframe closed by the next picture", len(frames))
	}
	got := nalus(t, frames[0])
	want := [][]byte{sps, pps, idr, slice2}
	if len(got) != len(want) {
		t.Fatalf("keyframe NALs = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("NAL %d = % x, want % x", i, got[i], want[i])
		}
	}
	// The last frame is whole only once the stream goes quiet.
	rest := a.flush()
	if len(rest) != 1 || !bytes.Equal(nalus(t, rest[0])[0], pframe) {
		t.Fatalf("flush = %v, want the P frame", rest)
	}
	if more := a.flush(); len(more) != 0 {
		t.Fatalf("second flush = %v, want nothing", more)
	}
}

func TestAccessUnitsSurviveChunksSplitAnywhere(t *testing.T) {
	stream := annexB(sps, pps, idr, pframe, pframe)
	for cut := 1; cut < len(stream); cut++ {
		var a accessUnits
		frames := append(a.write(stream[:cut]), a.write(stream[cut:])...)
		frames = append(frames, a.flush()...)
		if len(frames) != 3 {
			t.Fatalf("cut at %d: %d frames, want 3", cut, len(frames))
		}
	}
}

func TestFlushHoldsParameterSetsForTheNextPicture(t *testing.T) {
	var a accessUnits
	a.write(annexB(sps, pps))
	if got := a.flush(); len(got) != 0 {
		t.Fatalf("flush without picture data = %v", got)
	}
	a.write(annexB(idr))
	got := a.flush()
	if len(got) != 1 || len(nalus(t, got[0])) != 3 {
		t.Fatalf("keyframe = %v, want sps, pps and the slice", got)
	}
}

// A call to the Mac says ready at once, sends no picture, and ends when the
// phone's input does: no Screen Sharing sign-in, so no password.
func TestAudioOnlyCallSkipsTheScreen(t *testing.T) {
	m := NewManager(&fakeEvents{}, slog.New(slog.DiscardHandler))
	c := macDisplay(m)
	c.views = []*liveView{{}}
	input := make(chan StreamInput)
	replies := make(chan StreamMessage, 4)
	done := make(chan error, 1)
	go func() {
		done <- m.Stream(context.Background(), StreamRequest{Versions: []int{1}, Screen: DisplayID, AudioOnly: true}, Phone{},
			func([]byte) error { t.Error("a call sent a frame with no sound switched on"); return nil },
			func(msg any) error { replies <- msg.(StreamMessage); return nil }, input)
	}()
	select {
	case msg := <-replies:
		if msg.Type != "ready" || msg.Ready == nil || msg.Ready.Version != 1 {
			t.Fatalf("first message %+v, want ready", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no ready")
	}
	close(input)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("a hung-up call ended with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call didn't end with the phone's input")
	}
}

// Only the Mac takes a call.
func TestAudioOnlyCallIsMacOnly(t *testing.T) {
	m := NewManager(&fakeEvents{}, slog.New(slog.DiscardHandler))
	c := newController(Screen{ID: "sim", Kind: KindSimulator, Platform: PlatformIOS}, m)
	m.controllers["sim"] = c
	c.views = []*liveView{{}}
	input := make(chan StreamInput)
	close(input)
	err := m.Stream(context.Background(), StreamRequest{Versions: []int{1}, Screen: "sim", AudioOnly: true}, Phone{},
		func([]byte) error { return nil }, func(any) error { return nil }, input)
	if err == nil {
		t.Fatal("a simulator took a call")
	}
}

// A call needs no video codec.
func TestNegotiateACallWithoutCodecs(t *testing.T) {
	ready, err := negotiate(StreamRequest{Versions: []int{1}, AudioOnly: true})
	if err != nil || ready.Version != 1 {
		t.Fatalf("ready %+v err %v", ready, err)
	}
}
