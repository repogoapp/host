package screens

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/screens/capture"
	"github.com/repogoapp/host/internal/screens/emulator"
)

// Events is the part of the host's emitter the screens use: each screen's
// live view is a room, screen:<id>, holding its latest view and desktop, and
// All says the list of them moved.
type Events interface {
	Publish(r emit.Room, ev emit.Stateful, judge func(cur emit.Event, ok bool) emit.Verdict) bool
	Join(d device.ID, r emit.Room) emit.Snapshot
	Leave(d device.ID, r emit.Room)
	All(emit.Event)
}

// Manager keeps one controller per screen a phone looks at or acts on, so
// every phone watching a screen sees the same settings.
type Manager struct {
	events       Events
	log          *slog.Logger
	audio        *audioSource
	watchDesktop func(*controller, context.Context)

	mu          sync.Mutex
	controllers map[string]*controller

	// Every view unlocks the same console session.
	unlockMu sync.Mutex

	// displays counts each device's open streams of this Mac's own screen,
	// two while a reconnect overlaps; displaysChanged hears a device's first
	// opening and its last closing.
	displaysMu      sync.Mutex
	displays        map[string]int
	displaysChanged func(device string, open bool)
}

func NewManager(events Events, log *slog.Logger) *Manager {
	return &Manager{audio: newAudioSource(), events: events, log: log, watchDesktop: (*controller).watchDesktop,
		controllers: map[string]*controller{}, displays: map[string]int{}}
}

// OnDisplayStreams tells fn when a device opens this Mac's screen with
// none open before, and when it closes its last; set once, at start.
func (m *Manager) OnDisplayStreams(fn func(device string, open bool)) {
	m.displaysMu.Lock()
	m.displaysChanged = fn
	m.displaysMu.Unlock()
}

// ShowsDisplay is whether the device has this Mac's screen open now.
func (m *Manager) ShowsDisplay(device string) bool {
	m.displaysMu.Lock()
	defer m.displaysMu.Unlock()
	return m.displays[device] > 0
}

// displayStream counts a device's stream of this Mac's screen opening (+1)
// or closing (-1), telling the watcher when the device's count leaves or
// reaches zero.
func (m *Manager) displayStream(device string, delta int) {
	m.displaysMu.Lock()
	before := m.displays[device]
	after := max(before+delta, 0)
	if after == 0 {
		delete(m.displays, device)
	} else {
		m.displays[device] = after
	}
	changed := m.displaysChanged
	m.displaysMu.Unlock()
	if changed != nil && (before == 0) != (after == 0) {
		changed(device, after > 0)
	}
}

func room(id string) emit.Room { return emit.Room("screen:" + id) }

// controller is the running screen's controller, made and read on first use.
func (m *Manager) controller(ctx context.Context, id string) (*controller, error) {
	c, made, err := m.lookup(ctx, id)
	if made {
		c.read(ctx)
	}
	return c, err
}

// current is the screen's controller with its settings just read, so a
// change made outside the app shows.
func (m *Manager) current(ctx context.Context, id string) (*controller, error) {
	c, _, err := m.lookup(ctx, id)
	if err == nil {
		c.read(ctx)
	}
	return c, err
}

// lookup finds the screen's controller, or makes it, its settings not yet
// read: made says which. One with a live view open, or seen running within
// seenFor, skips listing the devices. A screen seen shut down, or started
// again since, loses its controller: what the host set on it went with that run.
func (m *Manager) lookup(ctx context.Context, id string) (c *controller, made bool, err error) {
	m.mu.Lock()
	if c := m.controllers[id]; c != nil && (time.Since(c.seenAt) < seenFor || c.streaming()) {
		m.mu.Unlock()
		return c, false, nil
	}
	m.mu.Unlock()
	asked := time.Now()
	d, err := find(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if !d.Booted() {
		m.forget(id)
		return nil, false, ErrNotRunning
	}
	d.run = runOf(d)
	m.mu.Lock()
	old := m.controllers[id]
	if old != nil && old.d.serial == d.serial && old.d.run == d.run {
		old.seenAt = asked
		m.mu.Unlock()
		return old, false, nil
	}
	c = newController(d, m)
	c.seenAt = asked
	if old != nil && c.sim != nil {
		c.sim.prev = old.sim
	}
	m.controllers[id] = c
	m.mu.Unlock()
	// The last run's recording, input view and reader are for a screen
	// that's gone; stopping them waits for its action, so not here.
	if old != nil {
		go old.closeAgent()
	}
	return c, true, nil
}

// seenFor is how long a screen found running is taken to be still: a phone
// opening one asks for its settings, then its video about half a second
// later, and the video needn't wait for the devices to be listed again.
const seenFor = 2 * time.Second

// runOf names this run of a booted screen, so one started again outside the
// host is told from the last: the time a simulator's launchd started, or
// the emulator's process. Empty when neither can be read.
func runOf(d Screen) string {
	switch d.Kind {
	case KindSimulator:
		if d.data == "" {
			return ""
		}
		if info, err := os.Stat(filepath.Join(d.data, "var", "run", "launchd_bootstrap.plist")); err == nil {
			return info.ModTime().String()
		}
	case KindEmulator:
		if port, ok := consolePort(d.serial); ok {
			return emulator.Run(port)
		}
	}
	return ""
}

// forget drops a screen's controller: it shut down.
func (m *Manager) forget(id string) {
	m.mu.Lock()
	c := m.controllers[id]
	delete(m.controllers, id)
	m.mu.Unlock()
	if c != nil {
		c.closeAgent()
	}
}

// ViewResult is screens.view's reply: the room's view and desktop as the
// device joined it. Later pushes carry newer revisions.
type ViewResult struct {
	View    *ViewChanged    `json:"view,omitempty"`
	Desktop *DesktopChanged `json:"desktop,omitempty"`
}

// View joins the device to the screen's room and returns its state, read
// again so a change made outside the app shows.
func (m *Manager) View(ctx context.Context, d device.ID, id string) (ViewResult, error) {
	c, err := m.current(ctx, id)
	if err != nil {
		return ViewResult{}, err
	}
	if c.d.Kind == KindDisplay && displayNeedsPassword && !c.streaming() {
		c.spare.start(ctx, []string{"screencap"}, spareFor)
	}
	snap := m.events.Join(d, room(id))
	var out ViewResult
	if v, ok := snap.State["view"].(ViewChanged); ok {
		out.View = &v
	}
	if v, ok := snap.State["desktop"].(DesktopChanged); ok {
		out.Desktop = &v
	}
	return out, nil
}

// Leave takes the device out of the screen's room.
func (m *Manager) Leave(d device.ID, id string) { m.events.Leave(d, room(id)) }

// Boot starts a device; see Boot.
func (m *Manager) Boot(ctx context.Context, id string) error { return Boot(ctx, id) }

// Shutdown stops a device and, once it has stopped, forgets its controller.
func (m *Manager) Shutdown(ctx context.Context, id string) error {
	err := Shutdown(ctx, id)
	if err == nil {
		m.forget(id)
	}
	return err
}

// controller carries out a screen's actions, turning each into the
// platform's command, keeps the settings it reports, and holds its open
// live views.
type controller struct {
	d   Screen
	m   *Manager
	adb string
	// seenAt is when the devices were last listed with it running; the
	// manager's mu guards it.
	seenAt time.Time

	// publishMu orders the view's pushes, taken before mu: a push is a
	// socket write, which mustn't hold up the frames reading mu.
	publishMu sync.Mutex
	mu        sync.Mutex
	state     State
	// orientation is the UIDeviceOrientation the host last turned it to:
	// 1 portrait, 2 upside down, 3 landscape left, 4 landscape right.
	orientation int
	// rotation is how far, clockwise, the framebuffer turns to show the
	// screen upright: 0, 90, 180 or -90. Each view's simcap turns its frames
	// by it before encoding, so they go out upright and picture in picture
	// on the phone takes the screen's shape. A rotate sets it as it starts:
	// the screen starts turning before the device answers.
	rotation int
	// native is how far, clockwise in degrees, the lit panel is mounted in
	// the device: a foldable's inner one lies on its side.
	native int
	// laid is set while a laptop pose has the device on its side, having found
	// it upright.
	laid bool
	// heldAt is the turn an Android emulator draws its frames at, once
	// androidcap says: quarter turns counterclockwise.
	heldAt *int
	// heldTurns is State.Held, as devicectl last said; nil until it has.
	heldTurns *int
	// foldable is set when simcap reports two panels (iOS) or the AVD has a
	// hinge (Android).
	foldable bool
	// hinge is where a foldable simulator's came to rest, in degrees, and
	// cover whether its cover is the panel lit.
	hinge float64
	cover bool
	// displayed is set once simcap reports the panel's turn, which then
	// decides rotation rather than the orientation the host asked for.
	displayed bool
	// activeScreen is the panel simcap shows, by the screen ID simctl's
	// --display takes; 0 until it says.
	activeScreen uint32
	// displayChangedAt is when simcap last reported a new panel or turn.
	displayChangedAt time.Time
	// views are the open live views, newest last: a Mac's action that needs
	// an input path takes the newest.
	views []*liveView
	// commands are simcap actions waiting for it to say they're done.
	nextCommand int
	commands    map[int]chan commandDone

	// sim plays a simulator's input; nil for any other screen.
	sim *simInput
	// spare is a Mac screen's capture waiting for its stream.
	spare spareCapture
	// agent is what an agent or the CLI drives the screen with: see agent.go.
	agent agentState

	// desktopMu orders desktop pushes; lastDesktop is the last one sent.
	desktopMu   sync.Mutex
	lastDesktop *DesktopView

	// restart asks an Android recorder to start again, and sizeChanged its
	// touches to read the screen again: a rotation or fold changed its size.
	restart     chan struct{}
	sizeChanged atomic.Bool
	// refresh asks a Mac screen's desktop to be read again, after an action.
	refresh chan struct{}
}

// liveView is one open /stream: forward writes to its capture, which on a
// Mac plays input too.
type liveView struct {
	phone   string
	done    <-chan struct{}
	forward func(capture.Input) error
}

func newController(d Screen, m *Manager) *controller {
	c := &controller{d: d, m: m, orientation: 1, commands: map[int]chan commandDone{},
		restart: make(chan struct{}, 1), refresh: make(chan struct{}, 1)}
	if d.Platform == PlatformAndroid {
		c.adb = androidTool("platform-tools", "adb")
		c.foldable = hasHinge(d.ID)
	}
	if d.Kind == KindSimulator && d.Platform == PlatformIOS {
		c.sim = &simInput{c: c}
	}
	return c
}

// read reads the device's settings, then sends the view.
func (c *controller) read(ctx context.Context) {
	var s State
	switch c.d.Platform {
	case PlatformIOS:
		s = c.readIOS(ctx)
		if c.d.Form != FormWatch {
			c.readHeld(ctx)
		}
	case PlatformAndroid:
		s = c.readAndroid(ctx)
	default:
		c.publish()
		return
	}
	c.update(func(cur *State) {
		// What the host set and can't read back stays.
		s.StatusBar, s.SlowAnimations = cur.StatusBar, cur.SlowAnimations
		if c.d.Platform == PlatformIOS {
			s.OnscreenKeyboard, s.Pose = cur.OnscreenKeyboard, mergePose(s.Pose, cur.Pose)
		}
		*cur = s
	})
}

// controls are the actions this screen takes.
func (c *controller) controls() []Control {
	if c.d.Kind == KindDisplay {
		return []Control{ControlText, ControlDesktop}
	}
	if c.d.Form == FormWatch {
		return []Control{ControlOpenURL, ControlLocation, ControlPush, ControlScreenshot, ControlRecord, ControlCrown}
	}
	out := []Control{ControlAppearance, ControlContentSize, ControlContrast, ControlStatusBar,
		ControlSlowAnimations, ControlRotate, ControlOpenURL, ControlLocation, ControlScreenshot, ControlRecord}
	// The capture reports a foldable's two panels once it streams; the
	// name says so before that, and when the report misses it.
	if c.foldable || c.d.Form == FormFoldable {
		out = append(out, ControlPose)
	}
	if c.d.Platform == PlatformAndroid {
		return append(out, ControlText)
	}
	out = append(out, ControlPush, ControlShake, ControlMemoryWarning, ControlOnscreenKeyboard)
	if !c.universalHID() || capture.UniversalHID {
		out = append(out, ControlText)
	}
	return out
}

// buttons are the hardware buttons this screen takes over /stream.
func (c *controller) buttons() []HardwareButton {
	switch {
	case c.d.Kind == KindDisplay:
		return []HardwareButton{}
	case c.d.Platform == PlatformAndroid:
		return []HardwareButton{ButtonHome, ButtonBack, ButtonRecents, ButtonLock, ButtonVolumeUp, ButtonVolumeDown}
	case c.d.Form == FormWatch:
		return []HardwareButton{ButtonHome, ButtonSide}
	}
	major := iosMajor(c.d.OS.Version)
	buttons := make([]HardwareButton, 0, 7)
	buttons = append(buttons, ButtonHome, ButtonAppSwitcher)
	if major < 27 {
		buttons = append(buttons, ButtonLock, ButtonSiri)
	}
	if major >= 26 && hasActionButton(c.d.Model) {
		buttons = append(buttons, ButtonAction)
	}
	return append(buttons, ButtonVolumeUp, ButtonVolumeDown)
}

// supports refuses an action this screen doesn't take.
func (c *controller) supports(control Control) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !slices.Contains(c.controls(), control) {
		return ErrUnsupported
	}
	return nil
}

// update changes the state and sends the view: snapshots go out in the
// order the changes were made.
func (c *controller) update(change func(*State)) { c.change(func() { change(&c.state) }) }

func (c *controller) publish() { c.change(func() {}) }

// change runs fn under mu, then sends the view it left.
func (c *controller) change(fn func()) {
	c.publishMu.Lock()
	defer c.publishMu.Unlock()
	c.mu.Lock()
	fn()
	c.state.Turns = c.turnsLocked()
	c.state.Held = c.heldTurns
	view := ViewChanged{Screen: c.d.ID, Controls: c.controls(), Buttons: c.buttons(), Recording: c.agent.recording != nil}
	if c.d.Kind != KindDisplay {
		state := c.state
		view.State = &state
	}
	c.mu.Unlock()
	c.m.events.Publish(room(c.d.ID), view, nil)
}

// turnsLocked is State.Turns; c.mu held.
func (c *controller) turnsLocked() *int {
	switch {
	case c.d.Kind == KindDisplay:
		return nil
	case c.d.Form == FormWatch:
		// Its panel says it's mounted sideways, but its picture is always upright.
		return ptr(0)
	case c.heldAt != nil:
		return ptr(*c.heldAt)
	case c.d.Platform == PlatformAndroid:
		return ptr(max(slices.Index(leftward, c.orientation), 0))
	}
	return ptr(((-(c.rotation+c.native)/90)%4 + 4) % 4)
}

func (c *controller) streaming() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.views) > 0
}

// publishDesktop sends the Mac's desktop when it changed.
func (c *controller) publishDesktop(v DesktopView) {
	c.desktopMu.Lock()
	defer c.desktopMu.Unlock()
	if c.lastDesktop != nil && sameJSON(*c.lastDesktop, v) {
		return
	}
	c.lastDesktop = &v
	c.m.events.Publish(room(c.d.ID), DesktopChanged{Screen: c.d.ID, Desktop: v}, nil)
}

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

// open adds a live view whose input path is forward; close takes it away.
func (c *controller) open(forward func(capture.Input) error) (close func()) {
	return c.openView(&liveView{forward: forward})
}

func (c *controller) openView(v *liveView) func() {
	c.mu.Lock()
	c.views = append(c.views, v)
	c.mu.Unlock()
	if turn, ok := c.madeTurn(); ok {
		v.forward(turn)
	}
	return func() {
		c.mu.Lock()
		c.views = slices.DeleteFunc(c.views, func(x *liveView) bool { return x == v })
		c.mu.Unlock()
	}
}

// forward writes to the newest live view's input path.
func (c *controller) forward(in capture.Input) error {
	c.mu.Lock()
	var v *liveView
	if n := len(c.views); n > 0 {
		v = c.views[n-1]
	}
	c.mu.Unlock()
	if v == nil {
		return ErrNotStreaming
	}
	return v.forward(in)
}

func ptr[T any](v T) *T { return &v }

// turnInput tells a simcap the rotation; c.mu held.
func (c *controller) turnInput() capture.Input {
	return capture.Input{Action: capture.ActionTurn, Value: strconv.Itoa(((c.rotation/90)%4 + 4) % 4)}
}

// madeTurn is the turn a simcap just started is told: only one the host made
// itself. A simcap that reports its panel starts at the panel's own, which a
// turn from here would undo with a guess (portrait, for a device just met) or
// a stale one.
func (c *controller) madeTurn() (capture.Input, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.turnInput(), c.sim != nil && !c.displayed && c.rotation != 0
}

// showTurn has every open view turn its frames to the rotation and send one
// now: a still screen (the Home screen, which doesn't turn with the device)
// sends none of its own, so it would keep its unturned shape until
// something moved.
func (c *controller) showTurn() {
	c.mu.Lock()
	views := slices.Clone(c.views)
	turn := c.turnInput()
	c.mu.Unlock()
	if c.sim != nil {
		c.sim.turn(turn)
	}
	for _, v := range views {
		v.forward(turn)
		v.forward(capture.Input{Action: capture.ActionKeyframe})
	}
}

// commandWait is how long simcap may take to carry out an action.
const commandWait = 10 * time.Second

// command sends an action to the simulator's input process and waits for it
// to say it's done.
func (c *controller) command(ctx context.Context, in capture.Input) error {
	path, err := c.inputPath(ctx)
	if err != nil {
		return err
	}
	_, err = c.commandVia(ctx, path, in)
	return err
}

// commandDone is simcap's answer to an action: its error, and its data.
type commandDone struct {
	err  error
	data json.RawMessage
}

// commandVia sends an action to simcap through one input path and waits for
// its answer.
func (c *controller) commandVia(ctx context.Context, path func(capture.Input) error, in capture.Input) (json.RawMessage, error) {
	c.mu.Lock()
	c.nextCommand++
	in.ID = c.nextCommand
	done := make(chan commandDone, 1)
	c.commands[in.ID] = done
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.commands, in.ID)
		c.mu.Unlock()
	}()
	if err := path(in); err != nil {
		return nil, err
	}
	select {
	case d := <-done:
		return d.data, d.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(commandWait):
		return nil, errors.New("the simulator didn't answer")
	}
}

// fromSimcap takes a message simcap sent the host: the active panel and its
// turn, how an emulator is held, that its input plays, or that an action finished.
func (c *controller) fromSimcap(message []byte) {
	var m struct {
		Display *struct {
			Screen   uint32 `json:"screen"`
			Rotation int    `json:"rotation"`
			Native   int    `json:"native"`
			Foldable bool   `json:"foldable"`
			Cover    bool   `json:"cover"`
		} `json:"display"`
		// Held is androidcap's: the turn its next frames are drawn at.
		Held *int `json:"held"`
		// Hinge is where a foldable simulator's came to rest, in degrees.
		Hinge *float64 `json:"hinge"`
		// Input is the input process playing input, all but touches and keys
		// with an error.
		Input *struct {
			Error string `json:"error"`
		} `json:"input"`
		Done *struct {
			ID    int             `json:"id"`
			Error string          `json:"error"`
			Data  json.RawMessage `json:"data"`
		} `json:"done"`
	}
	if json.Unmarshal(message, &m) != nil {
		return
	}
	if d := m.Done; d != nil {
		c.mu.Lock()
		done := c.commands[d.ID]
		c.mu.Unlock()
		if done != nil {
			var err error
			if d.Error != "" {
				err = errors.New(d.Error)
			}
			done <- commandDone{err: err, data: d.Data}
		}
		return
	}
	if m.Input != nil && c.sim != nil {
		c.sim.ready(m.Input.Error)
	}
	if m.Held != nil {
		c.change(func() { c.heldAt = m.Held })
	}
	if m.Hinge != nil {
		c.hingeAt(*m.Hinge)
	}
	if m.Display == nil {
		return
	}
	turned := false
	c.change(func() {
		if c.activeScreen != m.Display.Screen || c.rotation != upright(m.Display.Rotation) {
			// A fold or turn moved everything: the last read's refs are gone.
			c.screenChangedLocked()
			// The first report says where it is, not that it moved: a fold
			// that started this view still waits for its own.
			if c.displayed {
				c.displayChangedAt = time.Now()
			}
		}
		c.foldable = c.foldable || m.Display.Foldable
		c.displayed = true
		c.activeScreen = m.Display.Screen
		c.cover = m.Display.Cover
		c.native = m.Display.Native
		turned = c.rotation != upright(m.Display.Rotation)
		c.rotation = upright(m.Display.Rotation)
		// The device's real turn, so the next rotate starts from it: one the
		// host assumed (portrait, for a device it just met) sent a turn the
		// device was already at, and nothing moved.
		c.orientation = orientationAt(m.Display.Rotation)
	})
	c.panelLit()
	if turned {
		// Off simcap's reader, which this is: the write goes to its input.
		go c.showTurn()
		if c.d.Platform == PlatformIOS && c.d.Kind == KindSimulator {
			go c.readHeld(context.Background())
		}
	}
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// shellQuote quotes s for the device's sh.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
