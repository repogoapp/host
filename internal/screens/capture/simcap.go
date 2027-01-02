// Package simcap is `repogo simcap`: a booted iOS simulator's screen as H.264
// on stdout, one frame per message (a 4-byte big-endian length, the capture
// time in microseconds, then the access unit), and input from stdin, through Xcode's private
// SimulatorKit. The host runs it as a child process for each live view, so a
// SimulatorKit that changed under an Xcode update can crash only that view, and
// `repogo simcap <udid> input` as one more for the simulator's input.
package capture

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync/atomic"
	"time"
)

// tellHost writes a message for the host beside the frames.
func tellHost(message map[string]any) {
	if b, err := json.Marshal(message); err == nil {
		tell(b)
	}
}

// Input is one line the host writes a capture child: a touch, its point a
// fraction of the screen as the frames show it (0 to 1 from the top left), a
// button, a key, or an action. An action with an ID is answered {"done":{"id","error"}}.
type Input struct {
	ID     int     `json:"id,omitempty"`
	Touch  string  `json:"touch,omitempty"` // down, move, up or cancel (the phone took the finger for a pinch)
	X      float64 `json:"x,omitempty"`
	Y      float64 `json:"y,omitempty"`
	Button string  `json:"button,omitempty"` // home, back, recents, lock, siri, crown, side, action, volume_up, volume_down
	// Action is one of the Action constants below; Value carries its argument.
	Action        string `json:"action,omitempty"`
	Value         string `json:"value,omitempty"`
	UnlockUntilMS int64  `json:"unlock_until_ms,omitempty"`
	Universal     bool   `json:"universal,omitempty"`

	// A Mac screen's trackpad and keyboard: the cursor where the phone keeps
	// it with the buttons held, wheel notches at it, one key pressed or released.
	Pointer *Pointer `json:"pointer,omitempty"`
	Scroll  *Scroll  `json:"scroll,omitempty"`
	Key     *Key     `json:"key,omitempty"`

	// Crown turns a watch's Digital Crown.
	Crown float64 `json:"crown,omitempty"`

	// Credit is how many frames the encoder may make now, replacing the
	// last credit: the host's pacer sends 1 when the phone can take
	// another. Until the first, every frame is encoded.
	Credit int `json:"credit,omitempty"`
	// Bitrate is the encoder's target in bits a second, as the host's pacer
	// finds the link allows.
	Bitrate int `json:"bitrate,omitempty"`
}

// Pointer is the cursor at a fraction of the screen, with buttons held: bit
// 0 the left button, 2 the right.
type Pointer struct {
	X       float64 `json:"x"`
	Y       float64 `json:"y"`
	Buttons byte    `json:"buttons"`
}

// Scroll is wheel notches at the cursor: positive DY scrolls the content
// down into view from above (wheel up), positive DX from the left.
type Scroll struct {
	DX int `json:"dx"`
	DY int `json:"dy"`
}

// Key is one X11 keysym pressed or released.
type Key struct {
	Keysym uint32 `json:"keysym"`
	Down   bool   `json:"down"`
}

// Valid reports whether in is a touch with its point on the screen, a button
// or an action.
func (in Input) Valid() bool {
	switch in.Touch {
	case "down", "move", "up", "cancel":
		return in.X >= 0 && in.X <= 1 && in.Y >= 0 && in.Y <= 1
	case "":
		if p := in.Pointer; p != nil {
			return p.X >= 0 && p.X <= 1 && p.Y >= 0 && p.Y <= 1
		}
		return in.Button != "" || in.Action != "" || in.Scroll != nil || in.Key != nil || in.Crown != 0 || in.Credit > 0 || in.Bitrate > 0
	}
	return false
}

// The actions a capture child carries out; the host runs the rest itself.
const (
	ActionRotate         = "rotate"          // Value: a UIDeviceOrientation, 1 to 4
	ActionKeyboard       = "keyboard"        // Value: on or off, the on-screen keyboard
	ActionPasteKeys      = "paste_keys"      // ⌘V, after the host set the device's pasteboard
	ActionUnlock         = "unlock"          // types Value only at the Mac login field
	ActionText           = "text"            // types Value
	ActionMemoryWarning  = "memory_warning"  //
	ActionSlowAnimations = "slow_animations" // Value: on or off
	ActionFold           = "fold"            // Value: closed, open, book or laptop (a foldable's pose)
	ActionVolume         = "volume"          // Value: volume_up or volume_down, through dtuhidd
	ActionAppSwitcher    = "app_switcher"    // the app switcher; Value SwitcherPress presses Home twice, else Home twice through dtuhidd, else the swipe
	ActionSelect         = "select"          // Value: simulator UDID, ID: selection on this stream
	ActionKeyframe       = "keyframe"        // the next frame a keyframe, sent even if the screen is still
	ActionVideo          = "video"           // video from now on: the app can't show the shared surface
	ActionTurn           = "turn"            // Value: quarter turns clockwise, 0 to 3, that show the framebuffer upright
	ActionElements       = "elements"        // what's on the screen by label, answered as the done message's data
	ActionScreenshot     = "screenshot"      // a Mac's screen as a JPEG, halved to Value's longest side (0 keeps it whole), answered as the done message's data
)

// FoldOpenUpright is ActionFold's other way to open: turned back upright too.
const FoldOpenUpright = "open_upright"

// FoldHalf is ActionFold's half open, held as it was.
const FoldHalf = "half"

// Typeable reports whether a US keyboard has a key for r: the rest is
// typed through the pasteboard.
func Typeable(r rune) bool {
	_, _, ok := keyFor(r)
	return ok
}

// onscreen is whether the on-screen keyboard was last turned on.
var onscreen bool

// keyboardReady is set once this session connected the hardware keyboard
// the phone's typing goes through: iOS counts key presses only from one,
// and a device may have been left with it off.
var keyboardReady bool

// withKeyboard runs typing that needs a connected hardware keyboard, as
// iOS counts key presses only from one: with the device showing its own
// keyboard, one is connected for the typing, then the on-screen one comes back.
func withKeyboard(typing func()) {
	if !onscreen {
		readyKeyboard()
		typing()
		return
	}
	onscreenKeyboard(false)
	time.Sleep(keyboardSettle)
	typing()
	time.Sleep(keyboardSettle)
	onscreenKeyboard(true)
}

// readyKeyboard connects that keyboard once, unless the device is set to
// show its own, and waits for iOS to take it.
func readyKeyboard() {
	if keyboardReady || onscreen {
		return
	}
	keyboardReady = true
	if onscreenKeyboard(false) {
		time.Sleep(keyboardSettle)
	}
}

// keyboardSettle is how long iOS takes to take keys from a hardware keyboard
// just connected, and to finish them before it is disconnected.
const keyboardSettle = 400 * time.Millisecond

// Indigo button sources and the HID pages and usages DeviceKit's chrome.json
// gives the hardware buttons.
var buttons = map[string]func(){
	"home":        func() { button(0x0, 0) },
	"lock":        func() { button(0x1, 0) },
	"siri":        func() { button(0x400002, 300) }, // a tap is ignored; a hold invokes it
	"volume_up":   func() { hid(12, 233) },
	"volume_down": func() { hid(12, 234) },
	// A watch's: the Digital Crown has Home's usage.
	"crown": func() { serviceButton(consumerPage, menuUsage, 50) },
	"side":  func() { serviceButton(consumerPage, 149, 50) },
}

// ExitEncoderStalled is the exit status of a capture (simcap, screencap,
// androidcap) whose video encoder stopped answering, at its start or
// mid-view. The host starts a fresh process, and gives up with why when
// those stall straight away too. SIMCAP_EXIT_ENCODER_STALLED in
// simcap_darwin.h matches.
const ExitEncoderStalled = 75

// SwitcherPress is ActionAppSwitcher's Value for the Home button's double
// press, where the device takes it.
const SwitcherPress = "press"

// Run streams udid's screen to out until in ends, taking the pacer's lines,
// keyframes, turns and ActionVideo from it. share is the app on this Mac that
// takes the simulator's own surface instead of frames, unless it can't.
// universal follows the panel lit through CoreDevice (iOS 26 and later). JSON for the
// host comes among the frames, its length's top bit set: a "display" as it changes.
func Run(developerDir, udid string, universal bool, share string, out *os.File, in io.Reader) error {
	if err := start(developerDir, udid, universal, share, out); err != nil {
		return err
	}
	defer stop()
	return inputs(in, func(input Input) {
		if input.Credit > 0 || input.Bitrate > 0 {
			pace(input)
			return
		}
		if input.Action == ActionSelect {
			if err := selectSimulator(developerDir, input.Value, input.ID, input.Universal); err != nil {
				tellHost(map[string]any{"selection_error": err.Error()})
			}
			return
		}
		playVideo(input)
	})
}

// RunInput plays in's lines on udid until in ends, and reads its elements,
// through Universal HID when universal (iOS 26 and later). It tells the host "input" once
// it takes them, with an error when touches and keys won't play; then each
// action's "done", and the "display" and "hinge" as they change.
func RunInput(developerDir, udid string, universal bool, out *os.File, in io.Reader) error {
	stuck, err := startInput(developerDir, udid, universal, out)
	if err != nil {
		return err
	}
	defer stop()
	// Touches map through the turn the panel is at, until the host sends one.
	turns.Store(int32(currentTurn()))
	ready := map[string]any{}
	if stuck != nil {
		ready["error"] = stuck.Error()
	}
	tellHost(map[string]any{"input": ready})
	var finger fingerState
	// Left down, the simulator reads every later touch as a second finger.
	defer finger.lift()
	// Let touches through during the hold, but release before stopping the link.
	holding := make(chan struct{}, 1)
	defer func() { holding <- struct{}{} }()
	return inputs(in, func(input Input) {
		finger.track(input)
		if input.Button == "action" {
			select {
			case holding <- struct{}{}:
				go func() {
					answer(input.ID, holdActionButton(serviceButton), nil)
					<-holding
				}()
			default:
				answer(input.ID, fmt.Errorf("Action button already held"), nil)
			}
			return
		}
		if input.Action == ActionElements {
			// A read takes up to seconds: off this loop, so touches don't wait.
			go func(id int) {
				data := elements()
				var err error
				if data == nil {
					err = fmt.Errorf("this simulator's screen can't be read by label")
				}
				answer(id, err, data)
			}(input.ID)
			return
		}
		answer(input.ID, play(input), nil)
	})
}

// A tap only previews the assignment. A hold invokes it.
func holdActionButton(press func(int, int, int) bool) error {
	if !press(11, 45, 1000) {
		return fmt.Errorf("couldn't hold the simulator's Action button")
	}
	return nil
}

// inputs hands each valid line of in to take, until in ends.
func inputs(in io.Reader, take func(Input)) error {
	lines := bufio.NewScanner(in)
	for lines.Scan() {
		var input Input
		if json.Unmarshal(lines.Bytes(), &input) == nil && input.Valid() {
			take(input)
		}
	}
	return lines.Err()
}

// playVideo carries out what the host asks of a view's own frames.
func playVideo(in Input) {
	switch in.Action {
	case ActionKeyframe:
		keyframe()
	case ActionVideo:
		video()
	case ActionTurn:
		if n, ok := quarterTurns(in); ok {
			turn(n)
		}
	}
}

// quarterTurns is an ActionTurn's Value.
func quarterTurns(in Input) (int, bool) {
	n, err := strconv.Atoi(in.Value)
	return n, err == nil && n >= 0 && n <= 3
}

// answer tells the host an action with an ID is done: its error, its data.
func answer(id int, err error, data json.RawMessage) {
	if id == 0 {
		return
	}
	done := map[string]any{"id": id}
	if err != nil {
		done["error"] = err.Error()
	}
	if data != nil {
		done["data"] = data
	}
	tellHost(map[string]any{"done": done})
}

// fingerState is whether the simulator has a finger down, and where, so a
// lost lift is made up before the next press and when the input ends.
type fingerState struct {
	down bool
	x, y float64
}

func (f *fingerState) track(in Input) {
	switch in.Touch {
	case "down":
		f.lift()
		f.down, f.x, f.y = true, in.X, in.Y
	case "move":
		f.x, f.y = in.X, in.Y
	case "up", "cancel":
		f.down = false
	}
}

func (f *fingerState) lift() {
	if f.down {
		touchAt(2, f.x, f.y)
		f.down = false
	}
}

// turns is the quarter turns, clockwise, the frames are turned by: what the
// host last sent as ActionTurn.
var turns atomic.Int32

// touchAt touches a point of the screen as the frames show it, at its place
// in the framebuffer, which stays in the device's portrait.
func touchAt(phase int, x, y float64) {
	x, y = framebufferPoint(x, y, int(turns.Load()))
	touch(phase, x, y)
}

// framebufferPoint is where a point of a frame turned clockwise by quarter
// turns lies in the framebuffer, both as fractions from the top left.
func framebufferPoint(x, y float64, turns int) (float64, float64) {
	switch turns {
	case 1:
		return y, 1 - x
	case 2:
		return 1 - x, 1 - y
	case 3:
		return 1 - y, x
	}
	return x, y
}

func play(in Input) error {
	switch in.Touch {
	case "down":
		touchAt(0, in.X, in.Y)
	case "move":
		touchAt(1, in.X, in.Y)
	case "up", "cancel":
		// Indigo touches have no cancel; a lift ends it.
		touchAt(2, in.X, in.Y)
	}
	if press, ok := buttons[in.Button]; ok {
		press()
	}
	if in.Key != nil {
		readyKeyboard()
		// A key from the phone: special keys and modifiers as pressed and
		// released, so ⇧ or ⌘ held from its row reaches the next key.
		if usage, ok := usageFor(in.Key.Keysym); ok {
			key(usage, in.Key.Down)
		}
	}
	if in.Crown != 0 && !crown(in.Crown) {
		return fmt.Errorf("this Xcode can't turn the Digital Crown")
	}
	switch in.Action {
	case ActionRotate:
		var orientation int
		if _, err := fmt.Sscan(in.Value, &orientation); err != nil || !rotate(orientation) {
			return fmt.Errorf("couldn't rotate: open Simulator on the Mac")
		}
	case ActionFold:
		if !fold(in.Value) {
			return fmt.Errorf("couldn't fold to %s", in.Value)
		}
	case ActionKeyboard:
		if !onscreenKeyboard(in.Value == "on") {
			return fmt.Errorf("couldn't change the on-screen keyboard")
		}
		onscreen = in.Value == "on"
		keyboardReady = !onscreen
	case ActionText:
		withKeyboard(func() { typeText(in.Value) })
	case ActionPasteKeys:
		// ⌘V into the focused field, the pasteboard already set by the host.
		withKeyboard(func() {
			key(commandKey, true)
			key(vKey, true)
			key(vKey, false)
			key(commandKey, false)
		})
	case ActionMemoryWarning:
		memoryWarning()
	case ActionVolume:
		usage := 233
		switch in.Value {
		case "volume_up":
		case "volume_down":
			usage = 234
		default:
			return fmt.Errorf("unknown volume button %q", in.Value)
		}
		if !serviceButton(consumerPage, usage, 80) {
			return fmt.Errorf("couldn't send the volume button to the simulator")
		}
	case ActionAppSwitcher:
		switch {
		case in.Value == SwitcherPress:
			doubleHome()
		case !serviceDoubleHome():
			appSwitcher()
		}
	case ActionSlowAnimations:
		caDebug("debug_slow_animations", in.Value == "on")
	case ActionTurn:
		if n, ok := quarterTurns(in); ok {
			turns.Store(int32(n))
		}
	}
	return nil
}

// doubleHome opens the app switcher as Simulator's own does: Home twice,
// which iOS 26 and later ignore.
func doubleHome() {
	buttons["home"]()
	time.Sleep(120 * time.Millisecond)
	buttons["home"]()
}

// Home's HID page and usage (Consumer, Menu), as dtuhidd takes the button.
const consumerPage, menuUsage = 0x0C, 0x40

// serviceDoubleHome opens the app switcher with Home pressed twice through
// dtuhidd, which takes the press where iOS 26 and later drop Indigo's. False,
// pressing nothing, where the simulator has no dtuhidd.
func serviceDoubleHome() bool {
	if !serviceButton(consumerPage, menuUsage, 50) {
		return false
	}
	time.Sleep(120 * time.Millisecond)
	serviceButton(consumerPage, menuUsage, 50)
	return true
}

// appSwitcher opens the app switcher with a slow swipe up from the bottom
// of the upright screen that pauses before it lifts; a quicker or shorter
// one went home on iOS 27's Duo.
func appSwitcher() {
	const from, to, steps = 0.995, 0.60, 50
	at := func(phase int, y float64) { touchAt(phase, 0.5, y) }
	at(0, from)
	for i := 1; i <= steps; i++ {
		time.Sleep(16 * time.Millisecond)
		at(1, from-(from-to)*float64(i)/steps)
	}
	time.Sleep(600 * time.Millisecond)
	at(2, to)
}

// typeText presses each character's key, with Shift where it needs one.
// Characters a US keyboard has no key for are skipped.
func typeText(text string) {
	for _, r := range text {
		usage, shift, ok := keyFor(r)
		if !ok {
			continue
		}
		if shift {
			key(leftShift, true)
		}
		key(usage, true)
		key(usage, false)
		if shift {
			key(leftShift, false)
		}
		time.Sleep(8 * time.Millisecond)
	}
}
