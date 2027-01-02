package screens

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/screens/capture"
	"github.com/repogoapp/host/internal/screens/vnc"
	"github.com/repogoapp/host/internal/testwait"
)

func TestSwitchOfferedOnlyToSimulatorVideoThatAsked(t *testing.T) {
	for _, test := range []struct {
		ask   bool
		share string
		want  bool
	}{{false, "", false}, {true, "local", false}, {true, "", true}} {
		c, _ := fakeSimulator(t)
		c.seenAt = time.Now()
		c.m.controllers[c.d.ID] = c
		req := StreamRequest{Screen: c.d.ID, Versions: []int{1}, Codecs: []Codec{CodecH264}, Switchable: test.ask, Share: test.share}
		stop := errors.New("ready")
		err := c.m.Stream(t.Context(), req, Phone{}, nil, func(v any) error {
			ready := v.(StreamMessage).Ready
			if ready == nil || ready.Switchable != test.want {
				t.Errorf("ready for %+v: %+v", test, ready)
			}
			if !test.ask {
				b, _ := json.Marshal(v)
				if string(b) != `{"type":"ready","ready":{"version":1,"codec":"h264"}}` {
					t.Errorf("legacy ready: %s", b)
				}
			}
			return stop
		}, make(chan StreamInput))
		if !errors.Is(err, stop) {
			t.Fatal(err)
		}
	}
}

func TestSwitchRoutesFramesControlsAndTouchesInOrder(t *testing.T) {
	a, first := fakeSimulator(t)
	b, second := fakeSimulator(t)
	b.d.Form = FormFoldable
	b.seenAt = time.Now()
	a.m.controllers[second] = b
	input := make(chan StreamInput, 5)
	input <- StreamInput{Touch: &TouchInput{Phase: TouchDown, X: 0.1}}
	input <- StreamInput{SelectScreen: &SelectScreenInput{ID: 1, Screen: second}}
	input <- StreamInput{Touch: &TouchInput{Phase: TouchDown, X: 0.8}}
	input <- StreamInput{Touch: &TouchInput{Phase: TouchUp, X: 0.8}}
	events := make(chan sourceEvent, 3)
	var order []string
	newFrame := make(chan struct{})
	pace := newPacer()
	f := &framer{pace: pace, meter: newMeter(pace), send: func(frame []byte) error {
		picture := string(frame[frameHeaderSize:])
		order = append(order, picture)
		if picture == "new" {
			close(newFrame)
		}
		return nil
	}}
	send := func(in capture.Input) error {
		if in.Action != capture.ActionSelect {
			return nil
		}
		if in.ID != 1 || in.Value != second {
			t.Errorf("selection %+v", in)
		}
		events <- sourceEvent{frame: append(make([]byte, 8), "old"...)}
		events <- sourceEvent{message: []byte(`{"selected":1}`)}
		events <- sourceEvent{frame: append(make([]byte, 8), "new"...)}
		return nil
	}
	reply := func(value any) error {
		v := value.(StreamMessage).Selected
		if v == nil || v.Screen != second || v.ID != 1 || !slices.Contains(v.Controls, ControlPose) || !slices.Contains(v.Buttons, ButtonHome) {
			t.Errorf("wrong controls %+v", v)
		}
		order = append(order, "selected")
		return nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	s := mediaStream{framed: f, reply: reply, input: input}
	go func() { done <- s.routeSimulators(ctx, a, send, events) }()
	testwait.For(t, "both devices to release input", func() bool { return len(played(t, first)) >= 2 && len(played(t, second)) >= 2 })
	select {
	case <-newFrame:
	case <-ctx.Done():
		t.Fatal("missing new frame")
	}
	close(input)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(order, []string{"old", "selected", "new"}) {
		t.Errorf("order %v", order)
	}
	if got := played(t, first); len(got) != 2 || got[0].X != 0.1 || got[1].Touch != "cancel" {
		t.Errorf("first %+v", got)
	}
	if got := played(t, second); len(got) != 2 || got[0].X != 0.8 || got[1].Touch != "up" {
		t.Errorf("second %+v", got)
	}
	if a.streaming() || b.streaming() {
		t.Error("a view leaked")
	}
}

func TestSwitchRejectsDesktopAndUnexpectedMarkers(t *testing.T) {
	for _, invalid := range []string{DisplayID, "", "marker"} {
		c, _ := fakeSimulator(t)
		events := make(chan sourceEvent, 1)
		input := make(chan StreamInput, 1)
		if invalid == "marker" {
			events <- sourceEvent{message: []byte(`{"selected":1}`)}
		} else {
			input <- StreamInput{SelectScreen: &SelectScreenInput{ID: 1, Screen: invalid}}
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		s := mediaStream{framed: &framer{pace: newPacer()}, input: input}
		err := s.routeSimulators(ctx, c, func(capture.Input) error { return nil }, events)
		cancel()
		if err == nil || c.streaming() {
			t.Errorf("accepted %q or left its input open", invalid)
		}
	}
}

func TestDesktopRequiresSeparateOfferAndLogin(t *testing.T) {
	sim, _ := fakeSimulator(t)
	mac := macDisplay(sim.m)
	for _, c := range []*controller{sim, mac} {
		for _, req := range []StreamRequest{
			{}, {Switchable: true}, {SwitchDesktop: true},
			{Switchable: true, SwitchDesktop: true, AudioOnly: true},
			{Switchable: true, SwitchDesktop: true, Share: "local"},
		} {
			var ready StreamReady
			ready.offer(req, c)
			if ready.SwitchDesktop {
				t.Errorf("unexpected desktop offer for %+v", req)
			}
		}
	}
	s := mediaStream{ready: StreamReady{Switchable: true}, id: 3}
	selectMac := &SelectScreenInput{ID: 4, Screen: DisplayID, Password: "fixture"}
	if s.checkSwitch(sim, selectMac) == nil {
		t.Fatal("simulator-only stream accepted a desktop")
	}
	s.ready.SwitchDesktop = true
	if s.checkSwitch(sim, selectMac) != nil {
		t.Fatal("desktop switch refused")
	}
	if s.checkSwitch(sim, &SelectScreenInput{ID: 4, Screen: DisplayID}) == nil {
		t.Fatal("accepted a missing login")
	}
	if s.checkSwitch(mac, &SelectScreenInput{ID: 4, Screen: sim.d.ID, Password: "fixture"}) == nil {
		t.Fatal("forwarded a login to a simulator")
	}
	if s.checkSwitch(mac, &SelectScreenInput{ID: 3, Screen: sim.d.ID}) == nil {
		t.Fatal("accepted a stale return")
	}
}

// Run in the test child. The display must receive a login before it can
// emit even one frame. A simulator needs only its capture arguments.
func fakeSwitchVideo(kind string) {
	decoder := json.NewDecoder(os.Stdin)
	if kind == "screencap" {
		var login struct{ Password string }
		if err := decoder.Decode(&login); err != nil || login.Password != "fixture" {
			os.Stderr.WriteString(vnc.ErrRefused.Error())
			os.Exit(1)
		}
	}
	write := func(label string) {
		frame := append(make([]byte, 12), label...)
		binary.BigEndian.PutUint32(frame, uint32(len(frame)-4))
		os.Stdout.Write(frame)
	}
	write(kind)
	for {
		var in capture.Input
		if decoder.Decode(&in) != nil {
			break
		}
		if p := in.Pointer; kind == "screencap" && p != nil && p.X == 0.25 && p.Buttons == 1 {
			write("pointer")
		}
		if kind == "simcap" && in.Action == capture.ActionKeyframe {
			write("refresh")
		}
	}
	os.Exit(0)
}
