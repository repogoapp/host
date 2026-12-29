package screens

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/screens/capture"
)

// fakeEvents keeps what the screens publish, in order.
type fakeEvents struct{ sent []emit.Stateful }

func (f *fakeEvents) Publish(_ emit.Room, ev emit.Stateful, _ func(emit.Event, bool) emit.Verdict) bool {
	f.sent = append(f.sent, ev)
	return true
}
func (f *fakeEvents) Join(device.ID, emit.Room) emit.Snapshot { return emit.Snapshot{} }
func (f *fakeEvents) Leave(device.ID, emit.Room)              {}
func (f *fakeEvents) All(emit.Event)                          {}

func testController(d Screen) (*controller, *fakeEvents) {
	events := &fakeEvents{}
	return newController(d, NewManager(events, slog.New(slog.DiscardHandler))), events
}

func TestTurnGoesRoundBothWays(t *testing.T) {
	o := 1
	for _, want := range []int{3, 2, 4, 1} {
		if o = turn(o, TurnLeft); o != want {
			t.Fatalf("left = %d, want %d", o, want)
		}
	}
	for _, want := range []int{4, 2, 3, 1} {
		if o = turn(o, TurnRight); o != want {
			t.Fatalf("right = %d, want %d", o, want)
		}
	}
}

// However the device is held, and whichever panel is lit, a rotate moves it one quarter.
func TestRotateStartsFromHowTheDeviceIsHeld(t *testing.T) {
	for _, native := range []int{0, 270, -90} {
		for held, orientation := range leftward {
			c := &controller{rotation: iosRotation(turn(onPanel(orientation, native), TurnLeft)), native: native}
			if got := *c.turnsLocked(); got != (held+1)%4 {
				t.Errorf("held %d, panel at %d, turned left: %d", held, native, got)
			}
		}
	}
}

func TestIOSRotationTurnsTheFramebufferUpright(t *testing.T) {
	for o, want := range map[int]int{1: 0, 2: 180, 3: -90, 4: 90} {
		if got := iosRotation(o); got != want {
			t.Errorf("iosRotation(%d) = %d, want %d", o, got, want)
		}
	}
}

func TestUprightTurnsLikeCoreDeviceReports(t *testing.T) {
	for degrees, want := range map[int]int{0: 0, 90: 90, 180: 180, 270: -90, -90: -90} {
		if got := upright(degrees); got != want {
			t.Errorf("upright(%d) = %d, want %d", degrees, got, want)
		}
	}
}

// turns is the turn a controller's views were last told to give their frames.
func turns(c *controller) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return ((c.rotation/90)%4 + 4) % 4
}

// A second panel adds the pose control, and the panel's turn turns the
// frames from then on; each change sends the view.
func TestSimcapDisplayAddsPoseAndTurnsTheFrames(t *testing.T) {
	c, events := testController(Screen{ID: "A", Kind: KindSimulator, Platform: PlatformIOS, OS: OS{Name: "iOS", Version: "27.1"}})
	c.fromSimcap([]byte(`{"display":{"screen":2,"rotation":90,"foldable":true}}`))
	if !slices.Contains(c.controls(), ControlPose) || turns(c) != 1 {
		t.Fatalf("controls %v turns %d", c.controls(), turns(c))
	}
	view, ok := events.sent[len(events.sent)-1].(ViewChanged)
	if !ok || !slices.Contains(view.Controls, ControlPose) || view.State == nil {
		t.Fatalf("sent %+v, want the view with pose", events.sent)
	}
	c.fromSimcap([]byte(`{"display":{"screen":2,"rotation":270}}`))
	if turns(c) != 3 {
		t.Fatalf("turns %d, want 3", turns(c))
	}
}

// An action simcap reports done, failed or not, answers the one waiting for it.
func TestSimcapDoneAnswersItsCommand(t *testing.T) {
	c, _ := testController(Screen{ID: "A", Kind: KindSimulator, Platform: PlatformIOS})
	done := make(chan commandDone, 1)
	c.commands[7] = done
	c.fromSimcap([]byte(`{"done":{"id":7,"error":"couldn't fold to tent"}}`))
	if d := <-done; d.err == nil || d.err.Error() != "couldn't fold to tent" {
		t.Fatalf("err = %v", d.err)
	}
	c.commands[8] = done
	c.fromSimcap([]byte(`{"done":{"id":8,"data":{"width":402}}}`))
	if d := <-done; d.err != nil || string(d.data) != `{"width":402}` {
		t.Fatalf("done = %v %s", d.err, d.data)
	}
}

func TestActionsWithoutALiveViewSaySo(t *testing.T) {
	c, _ := testController(Screen{ID: "A", Kind: KindSimulator, Platform: PlatformIOS})
	err := c.forward(capture.Input{Action: capture.ActionMemoryWarning})
	if !errors.Is(err, ErrNotStreaming) || errkind.Of(err) != errkind.Unavailable {
		t.Fatalf("err = %v (kind %v)", err, errkind.Of(err))
	}
	if data, ok := err.(*Error); !ok || data.ErrorData().(ErrorData).Code != ErrorNotStreaming {
		t.Fatalf("err %v carries no not_streaming code", err)
	}
}

func TestIOSMajorReadsTheVersion(t *testing.T) {
	if iosMajor("27.1") != 27 || iosMajor("18.2") != 18 || iosMajor("") != 0 {
		t.Fatal("iosMajor misread a version")
	}
}

func TestNearestSizeRoundsAndroidScales(t *testing.T) {
	for scale, want := range map[float64]ContentSize{1.0: "large", 1.3: "extra-extra-extra-large", 0.87: "small", 2.0: "accessibility-extra-extra-extra-large"} {
		if got := nearestSize(scale); got != want {
			t.Errorf("nearestSize(%g) = %s, want %s", scale, got, want)
		}
	}
}

// What the phone sends goes to the device's path in order, except what the
// host does itself: iOS 26's Home, and typing that needs the pasteboard.
func TestTranslateSplitsTheDevicePathFromTheHosts(t *testing.T) {
	ios26, _ := testController(Screen{ID: "A", Kind: KindSimulator, Platform: PlatformIOS, OS: OS{Name: "iOS", Version: "26.3"}})
	ios18, _ := testController(Screen{ID: "B", Kind: KindSimulator, Platform: PlatformIOS, OS: OS{Name: "iOS", Version: "18.2"}})
	android, _ := testController(Screen{ID: "C", Kind: KindEmulator, Platform: PlatformAndroid})
	home := StreamInput{Type: "button", Button: &ButtonInput{Button: ButtonHome}}
	if items := ios26.translate(home); len(items) != 1 || items[0].host == nil {
		t.Fatalf("iOS 26 home = %+v, want the host's springboard launch", items)
	}
	if items := ios18.translate(home); len(items) != 1 || items[0].device.Button != "home" {
		t.Fatalf("iOS 18 home = %+v", items)
	}
	if items := android.translate(StreamInput{Type: "button", Button: &ButtonInput{Button: ButtonSiri}}); len(items) != 0 {
		t.Fatalf("Android took Siri: %+v", items)
	}
	second := StreamInput{Type: "touch", Touch: &TouchInput{Finger: 1, Phase: TouchDown, X: 0.5, Y: 0.5}}
	if items := android.translate(second); len(items) != 0 {
		t.Fatalf("a second finger was played: %+v", items)
	}
	text := StreamInput{Type: "text", Text: &TextInput{Text: "café"}}
	if items := ios26.translate(text); len(items) != 1 || items[0].host == nil {
		t.Fatalf("iOS text = %+v, want the host's typing", items)
	}
	if items := android.translate(text); len(items) != 1 || items[0].device.Value != "café" {
		t.Fatalf("Android text = %+v", items)
	}
	pointer := StreamInput{Type: "pointer", Pointer: &PointerInput{X: 0.1, Y: 0.2, Left: true, Right: true}}
	if items := android.translate(pointer); len(items) != 1 || items[0].device.Pointer.Buttons != 5 {
		t.Fatalf("pointer = %+v", items)
	}
}

func TestSplitTypeableKeepsOrder(t *testing.T) {
	runs := splitTypeable("ab é!😀c")
	var got []string
	for _, r := range runs {
		got = append(got, r.text)
	}
	if want := []string{"ab ", "é", "!", "😀", "c"}; !slices.Equal(got, want) {
		t.Fatalf("runs %q, want %q", got, want)
	}
}

func TestVolumeButtonsUseTheSimulatorButtonServiceFromIOS27(t *testing.T) {
	for _, version := range []string{"26.5", "27.0", "27.2"} {
		c, _ := testController(Screen{Kind: KindSimulator, Platform: PlatformIOS, OS: OS{Name: "iOS", Version: version}})
		for _, b := range []HardwareButton{ButtonVolumeUp, ButtonVolumeDown} {
			got := c.translate(StreamInput{Button: &ButtonInput{Button: b}})
			if len(got) != 1 || got[0].host != nil {
				t.Fatalf("iOS %s %s: %+v", version, b, got)
			}
			want := capture.Input{Action: capture.ActionVolume, Value: string(b)}
			if version == "26.5" {
				want = capture.Input{Button: string(b)}
			}
			if got[0].device != want {
				t.Fatalf("iOS %s %s: got %+v, want %+v", version, b, got[0].device, want)
			}
		}
	}
}

func TestIOS27OffersTypingOnlyWithUniversalHID(t *testing.T) {
	c, _ := testController(Screen{Kind: KindSimulator, Platform: PlatformIOS, OS: OS{Name: "iOS", Version: "27.0"}})
	if !c.universalHID() {
		t.Fatal("iOS 27 takes input through Universal HID")
	}
	if slices.Contains(c.controls(), ControlText) != capture.UniversalHID {
		t.Fatalf("controls %v: text offered without the bridge, or missing with it", c.controls())
	}
	for _, b := range []HardwareButton{ButtonLock, ButtonSiri} {
		if slices.Contains(c.buttons(), b) {
			t.Fatalf("buttons %v offer %s, which iOS 27 ignores", c.buttons(), b)
		}
	}
	// The on-screen keyboard is a CoreSimulator setting, not an HID message.
	if !slices.Contains(c.controls(), ControlOnscreenKeyboard) {
		t.Fatalf("controls %v lack the on-screen keyboard", c.controls())
	}
	// iOS 26 takes touches and keys as 27 does, and its buttons as before.
	for version, universal := range map[string]bool{"26.5": true, "18.2": false} {
		old, _ := testController(Screen{Kind: KindSimulator, Platform: PlatformIOS, OS: OS{Name: "iOS", Version: version}})
		if old.universalHID() != universal || !slices.Contains(old.buttons(), ButtonLock) {
			t.Fatalf("iOS %s: universal %v, buttons %v", version, old.universalHID(), old.buttons())
		}
	}
}

// A watch refuses simctl's settings and has a crown: its own controls, and
// Home is the crown pressed, not SpringBoard opened.
func TestAWatchOffersItsCrownAndNoPhoneSettings(t *testing.T) {
	watch, _ := testController(Screen{Kind: KindSimulator, Platform: PlatformIOS, OS: OS{Name: "watchOS", Version: "27.3"}, Form: FormWatch})
	phone, _ := testController(Screen{Kind: KindSimulator, Platform: PlatformIOS, OS: OS{Name: "iOS", Version: "27.3"}, Form: FormPhone})
	for _, control := range []Control{ControlAppearance, ControlRotate, ControlStatusBar, ControlText} {
		if slices.Contains(watch.controls(), control) {
			t.Fatalf("a watch offers %s", control)
		}
	}
	if !slices.Contains(watch.controls(), ControlCrown) || slices.Contains(phone.controls(), ControlCrown) {
		t.Fatal("the crown is a watch's alone")
	}
	watch.native = 90
	if got := *watch.turnsLocked(); got != 0 {
		t.Fatalf("a watch is turned %d", got)
	}
	turn := StreamInput{Crown: &CrownInput{Delta: -12}}
	if got := watch.translate(turn); len(got) != 1 || got[0].device.Crown != -12 {
		t.Fatalf("a turn became %+v", got)
	}
	if got := phone.translate(turn); got != nil {
		t.Fatalf("a phone took a turn: %+v", got)
	}
	if got := watch.translate(StreamInput{Crown: &CrownInput{Delta: maxCrown + 1}}); got != nil {
		t.Fatalf("took too large a turn: %+v", got)
	}
	for button, want := range map[HardwareButton]string{ButtonHome: "crown", ButtonSide: "side"} {
		if got := watch.button(button); len(got) != 1 || got[0].host != nil || got[0].device.Button != want {
			t.Fatalf("%s became %+v", button, got)
		}
	}
	if got := watch.button(ButtonVolumeUp); got != nil {
		t.Fatalf("a watch took volume up: %+v", got)
	}
}

// Moves fold into the latest; a press, a lift or a key is never dropped.
func TestInputQueueFoldsMovesAndKeepsTransitions(t *testing.T) {
	q := newInputQueue()
	touch := func(phase string, x float64) item { return item{device: capture.Input{Touch: phase, X: x}} }
	q.push(touch("down", 0.1))
	for i := range 2000 {
		q.push(touch("move", float64(i)/2000))
	}
	q.push(touch("up", 0.9))
	for range 600 {
		q.push(item{device: capture.Input{Key: &capture.Key{Keysym: 'a', Down: true}}})
	}
	q.close()
	var phases []string
	keys := 0
	for {
		it, ok := q.next(t.Context())
		if !ok {
			break
		}
		if it.device.Key != nil {
			keys++
			continue
		}
		phases = append(phases, it.device.Touch)
	}
	if !slices.Equal(phases, []string{"down", "move", "up"}) || keys != 600 {
		t.Fatalf("phases %v keys %d", phases, keys)
	}
}

func TestNegotiatePicksTheNewestCommonVersion(t *testing.T) {
	ready, err := negotiate(StreamRequest{Versions: []int{1, 2}, Codecs: []Codec{CodecHEVC, CodecH264}})
	if err != nil || ready.Version != 1 || ready.Codec != CodecH264 {
		t.Fatalf("ready %+v err %v", ready, err)
	}
	_, err = negotiate(StreamRequest{Versions: []int{2}, Codecs: []Codec{CodecH264}})
	var coded *Error
	if !errors.As(err, &coded) || coded.Code != ErrorUnsupportedVersion {
		t.Fatalf("version 2 only: %v", err)
	}
}

// Every frame carries its size, codec, flags, turn, sequence and time; the
// turn is 0 on a turned simulator too, its frames turned before they're sent.
func TestFrameHeader(t *testing.T) {
	c, _ := testController(Screen{Kind: KindSimulator, Platform: PlatformIOS})
	c.rotation = -90
	var sent [][]byte
	f := &framer{c: c, send: func(b []byte) error { sent = append(sent, b); return nil }}
	nal := func(typ byte) []byte { return append(binary.BigEndian.AppendUint32(nil, 2), typ, 0x80) }
	keyframe := append(append(nal(7), nal(8)...), nal(5)...)
	f.frame(keyframe, 1234)
	f.frame(nal(1), 0)
	h := sent[0]
	if h[0] != 16 || h[1] != 1 || h[2] != frameKeyframe|frameParameterSets || h[3] != 0 ||
		binary.BigEndian.Uint32(h[4:]) != 0 || binary.BigEndian.Uint64(h[8:]) != 1234 || len(h) != 16+len(keyframe) {
		t.Fatalf("keyframe header % x", h[:16])
	}
	if p := sent[1]; p[2] != 0 || binary.BigEndian.Uint32(p[4:]) != 1 {
		t.Fatalf("second header % x", p[:16])
	}
}

func TestOrientationFollowsTheDisplaySimcapReports(t *testing.T) {
	for degrees, want := range map[int]int{0: 1, 90: 4, 180: 2, 270: 3, -90: 3} {
		if got := orientationAt(degrees); got != want {
			t.Fatalf("orientationAt(%d) = %d, want %d", degrees, got, want)
		}
	}
	c, _ := testController(Screen{ID: "duo", Platform: PlatformIOS, Kind: KindSimulator})
	c.fromSimcap([]byte(`{"display":{"screen":3,"rotation":270,"foldable":true}}`))
	c.mu.Lock()
	orientation := c.orientation
	c.mu.Unlock()
	if orientation != 3 {
		t.Fatalf("orientation after a reported 270 = %d, want 3", orientation)
	}
}

// A view is told the turn as it opens; a rotate turns every view's frames as
// it starts, and back, with a frame at the previous turn, when it fails.
func TestARotateTurnsTheViewsFrames(t *testing.T) {
	c, _ := testController(Screen{ID: "duo", Platform: PlatformIOS, Kind: KindSimulator})
	c.rotation = 90
	var got []string
	close := c.open(func(in capture.Input) error {
		got = append(got, in.Action+":"+in.Value)
		return nil
	})
	defer close()
	was := c.aimAt(3)
	c.missed(was)
	want := []string{"turn:1", "turn:3", "turn:1", "keyframe:"}
	if !slices.Equal(got, want) {
		t.Fatalf("view got %q, want %q", got, want)
	}
}

// A view that opens on a device the host only guessed at, or one simcap
// reports, isn't sent a turn: simcap starts at the panel's own, and a turn
// sent after its first frame showed it sideways, then flipped.
func TestAViewOpensAtThePanelsOwnTurn(t *testing.T) {
	for name, set := range map[string]func(*controller){
		"just met":  func(*controller) {},
		"displayed": func(c *controller) { c.displayed, c.rotation = true, 90 },
	} {
		c, _ := testController(Screen{ID: "duo", Platform: PlatformIOS, Kind: KindSimulator})
		set(c)
		var got []string
		close := c.open(func(in capture.Input) error {
			got = append(got, in.Action+":"+in.Value)
			return nil
		})
		close()
		if len(got) != 0 {
			t.Fatalf("%s: view got %q, want nothing", name, got)
		}
	}
}

func TestParseOrientationReadsDevicectl(t *testing.T) {
	for out, want := range map[string]int{
		"Current Device Orientation: portrait\n":                  1,
		"Current Device Orientation: portraitUpsideDown\n":        2,
		"12:00 note\nCurrent Device Orientation: landscapeLeft\n": 3,
		"New Device Orientation: landscapeRight":                  4,
	} {
		if got, ok := parseOrientation(out); !ok || got != want {
			t.Fatalf("parseOrientation(%q) = %d, %v; want %d", out, got, ok, want)
		}
	}
	for _, out := range []string{"", "Current Device Orientation: faceUp\n", "ERROR: The specified device was not found."} {
		if _, ok := parseOrientation(out); ok {
			t.Fatalf("parseOrientation(%q) read an orientation", out)
		}
	}
}

// Turns is how the device itself is held, whichever way its lit panel is mounted.
func TestTurnsHeld(t *testing.T) {
	duo, _ := testController(Screen{ID: "duo", Platform: PlatformIOS, Kind: KindSimulator, Form: FormFoldable})
	for _, c := range []struct {
		display string
		want    int
	}{
		{`{"screen":1,"rotation":0,"native":0}`, 0},
		{`{"screen":1,"rotation":270,"native":0}`, 1},
		{`{"screen":3,"rotation":90,"native":270}`, 0},
		{`{"screen":3,"rotation":0,"native":270}`, 1},
		{`{"screen":3,"rotation":180,"native":270}`, 3},
	} {
		duo.fromSimcap([]byte(`{"display":` + c.display + `}`))
		if got := duo.state.Turns; got == nil || *got != c.want {
			t.Errorf("%s: turns %v, want %d", c.display, got, c.want)
		}
	}
	fold, _ := testController(Screen{ID: "fold", Platform: PlatformAndroid, Kind: KindEmulator, Form: FormFoldable})
	fold.fromSimcap([]byte(`{"held":3}`))
	if got := fold.state.Turns; got == nil || *got != 3 {
		t.Errorf("held 3: turns %v", got)
	}
}

// Held is how the simulator is really held, whichever way its screen shows.
func TestHeldStaysThroughAFold(t *testing.T) {
	duo, events := testController(Screen{ID: "duo", Platform: PlatformIOS, Kind: KindSimulator, Form: FormFoldable})
	duo.publish()
	if duo.state.Held != nil {
		t.Fatalf("held %d before Xcode said", *duo.state.Held)
	}
	duo.change(func() { duo.heldTurns = ptr(1) })
	duo.fromSimcap([]byte(`{"display":{"screen":1,"rotation":0,"native":0}}`))
	view := events.sent[len(events.sent)-1].(ViewChanged)
	if got := view.State; *got.Turns != 0 || *got.Held != 1 {
		t.Errorf("closed on its side: turns %d, held %d, want 0 and 1", *got.Turns, *got.Held)
	}
}

// A fold leaves the device the way up it was; only a laptop from upright lays it down.
func TestFoldKeepsHowItsHeld(t *testing.T) {
	for _, c := range []struct {
		pose  Pose
		turns int
		laid  bool
		fold  string
		after bool
	}{
		{PoseLaptop, 0, false, "laptop", true},
		{PoseLaptop, 1, false, capture.FoldHalf, false},
		{PoseLaptop, 3, false, capture.FoldHalf, false},
		{PoseLaptop, 1, true, capture.FoldHalf, true},
		{PoseBook, 0, false, capture.FoldHalf, false},
		{PoseBook, 2, false, capture.FoldHalf, false},
		{PoseBook, 1, false, "book", false},
		{PoseOpen, 1, true, capture.FoldOpenUpright, false},
		{PoseOpen, 3, false, "open", false},
		{PoseClosed, 3, false, "closed", false},
	} {
		if fold, after := foldTo(c.pose, c.turns, c.laid); fold != c.fold || after != c.after {
			t.Errorf("%s held %d, laid %v: %s, %v", c.pose, c.turns, c.laid, fold, after)
		}
	}
}

// A screen just found running opens without the devices being listed again;
// one found a while ago is checked.
func TestLookupTrustsAScreenJustSeen(t *testing.T) {
	m := NewManager(&fakeEvents{}, slog.New(slog.DiscardHandler))
	c := newController(Screen{ID: "sim", Kind: KindSimulator, Platform: PlatformIOS}, m)
	m.controllers["sim"] = c
	// Listing fails or finds no such device either way.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	c.seenAt = time.Now()
	if got, made, err := m.lookup(ctx, "sim"); got != c || made || err != nil {
		t.Fatalf("just seen: %v, made %v, %v; want the same controller", got, made, err)
	}
	c.seenAt = time.Now().Add(-seenFor)
	if _, _, err := m.lookup(ctx, "sim"); err == nil {
		t.Fatal("a screen seen a while ago wasn't checked again")
	}
	m.forget("sim")
	if _, _, err := m.lookup(ctx, "sim"); err == nil {
		t.Fatal("a screen that shut down was still found")
	}
}

func TestActionButtonUsesDeviceTypeAndRuntime(t *testing.T) {
	for _, tc := range []struct {
		model, version string
		want           bool
	}{
		{"iPhone-18-Pro", "27.2", true},
		{"iPhone-15-Pro", "26.5", true},
		{"iPhone-Air", "27.2", true},
		{"iPhone-15", "27.2", false},
		{"iPhone-Duo", "27.2", false},
		{"iPhone-16", "18.2", false},
		{"", "27.2", false},
	} {
		c, _ := testController(Screen{Kind: KindSimulator, Platform: PlatformIOS, Name: "Renamed", Model: tc.model, OS: OS{Name: "iOS", Version: tc.version}})
		got := c.translate(StreamInput{Type: "button", Button: &ButtonInput{Button: ButtonAction}})
		if slices.Contains(c.buttons(), ButtonAction) != tc.want || (len(got) != 0) != tc.want {
			t.Fatalf("%s on %s: buttons %v, input %+v", tc.model, tc.version, c.buttons(), got)
		}
		if tc.want && (len(got) != 1 || got[0].device.Button != "action") {
			t.Fatalf("unexpected Action input: %+v", got)
		}
	}
}

func TestAgentActionButtonReportsHoldFailure(t *testing.T) {
	c, _ := testController(Screen{Kind: KindSimulator, Platform: PlatformIOS, Model: "iPhone-18-Pro", OS: OS{Name: "iOS", Version: "27.2"}})
	err := c.send(t.Context(), func(in capture.Input) error {
		if in.Button != "action" || in.ID == 0 {
			t.Fatalf("expected an acknowledged Action press, got %+v", in)
		}
		c.fromSimcap([]byte(fmt.Sprintf(`{"done":{"id":%d,"error":"link closed"}}`, in.ID)))
		return nil
	}, StreamInput{Button: &ButtonInput{Button: ButtonAction}})
	if err == nil || err.Error() != "link closed" {
		t.Fatalf("lost hold error: %v", err)
	}
}
