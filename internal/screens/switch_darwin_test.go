package screens

import (
	"context"
	"encoding/binary"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/testwait"
)

// Both captures are the test binary. No simulator, desktop or real
// credentials are needed, including for the refusal path.
func TestSwitchBetweenDesktopAndSimulator(t *testing.T) {
	for _, name := range []string{"round trip", "start on desktop", "login refused"} {
		t.Run(name, func(t *testing.T) {
			sim, id := fakeSimulator(t)
			sim.d.Form = FormWatch
			m := sim.m
			m.watchDesktop = func(*controller, context.Context) {}
			m.events = &viewEvents{views: make(chan ViewChanged, 16)}
			m.controllers[id] = sim
			mac := macDisplay(m)
			// Keep the fixtures listed while race-instrumented children exit.
			sim.seenAt = time.Now().Add(time.Minute)
			mac.seenAt = sim.seenAt
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			req := StreamRequest{Versions: []int{1}, Codecs: []Codec{CodecH264}, Screen: id, Switchable: true, SwitchDesktop: true}
			want := []string{"ready", "simcap", "display", "screencap", "pointer", "device", "simcap", "refresh"}
			login := "fixture"
			switch name {
			case "start on desktop":
				req.Screen, req.Password = DisplayID, login
				want = []string{"ready", "screencap", "pointer", "device", "simcap", "refresh"}
			case "login refused":
				login = "refuse"
				want = want[:2]
				refusedMu.Lock()
				saved := refusedAt
				refusedMu.Unlock()
				defer func() { refusedMu.Lock(); refusedAt = saved; refusedMu.Unlock() }()
			}
			input := make(chan StreamInput, 4)
			var order []string
			var count int
			reply := func(v any) error {
				msg := v.(StreamMessage)
				switch msg.Type {
				case "ready":
					if !msg.Ready.SwitchDesktop || !msg.Ready.Switchable {
						t.Error("no offer")
					}
					order = append(order, "ready")
				case "selected":
					pick := msg.Selected
					if pick.ID != count {
						t.Errorf("unexpected selection %d", pick.ID)
					}
					if pick.Screen == DisplayID {
						if !slices.Contains(pick.Controls, ControlDesktop) || len(pick.Buttons) != 0 {
							t.Error("wrong desktop controls")
						}
						order = append(order, "display")
					} else {
						if pick.Screen != id || !slices.Contains(pick.Buttons, ButtonHome) {
							t.Error("wrong device controls")
						}
						order = append(order, "device")
					}
				}
				return nil
			}
			send := func(b []byte) error {
				if int(binary.BigEndian.Uint32(b[4:])) != count {
					t.Error("sequence reset")
				}
				count++
				kind := string(b[frameHeaderSize:])
				order = append(order, kind)
				if m.ShowsDisplay("phone") != (kind == "screencap" || kind == "pointer") {
					t.Error("stale desktop ownership")
				}
				if kind == "screencap" {
					input <- StreamInput{Pointer: &PointerInput{X: 0.25, Left: true}}
					return nil
				}
				if kind == "refresh" {
					close(input)
					return nil
				}
				if kind == "simcap" && count > 1 {
					input <- StreamInput{Touch: &TouchInput{Phase: TouchDown, X: 0.75}}
					input <- StreamInput{Touch: &TouchInput{Phase: TouchUp, X: 0.75}}
					// A refresh travels through the same queue. Wait for it
					// before disconnecting, even if the input helper is starting.
					input <- StreamInput{Keyframe: &KeyframeInput{}}
					return nil
				}
				pick := &SelectScreenInput{ID: count, Screen: id}
				if kind == "simcap" {
					// The viewer joins the room while it unlocks the login.
					if _, err := m.View(ctx, "phone", DisplayID); err != nil {
						return err
					}
					pick.Screen, pick.Password = DisplayID, login
				}
				input <- StreamInput{SelectScreen: pick}
				return nil
			}
			err := m.Stream(ctx, req, Phone{ID: "phone"}, send, reply, input)
			if name == "login refused" {
				var failure *Error
				if !errors.As(err, &failure) || failure.Code != ErrorAuthRejected {
					t.Fatalf("login failure: %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			} else {
				testwait.For(t, "touch after desktop", func() bool { return len(played(t, id)) >= 2 })
				if got := played(t, id); len(got) != 2 || got[0].X != 0.75 || got[1].Touch != "up" {
					t.Fatalf("simulator inputs: %+v", got)
				}
			}
			if ctx.Err() != nil || !slices.Equal(order, want) {
				t.Fatalf("order %v, want %v (%v)", order, want, ctx.Err())
			}
			if m.ShowsDisplay("phone") || sim.streaming() || mac.streaming() {
				t.Fatal("view still held")
			}
		})
	}
}
