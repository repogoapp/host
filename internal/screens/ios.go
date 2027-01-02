package screens

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/screens/capture"
)

// ListIOS reads `xcrun simctl list devices available -j`.
func ListIOS(ctx context.Context) ([]Screen, error) {
	if ios, _ := available(ctx); !ios {
		return nil, nil
	}
	out, err := run(ctx, "xcrun", "simctl", "list", "devices", "available", "-j")
	if err != nil {
		return nil, err
	}
	return parseSimctl(out)
}

func parseSimctl(out []byte) ([]Screen, error) {
	var list struct {
		Devices map[string][]struct {
			UDID       string `json:"udid"`
			Name       string `json:"name"`
			State      string `json:"state"`
			DataPath   string `json:"dataPath"`
			DeviceType string `json:"deviceTypeIdentifier"`
		} `json:"devices"`
	}
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, err
	}
	var screens []Screen
	for runtimeID, sims := range list.Devices {
		os := runtimeOS(runtimeID)
		// tvOS and visionOS simulators aren't screens the phone drives, and an
		// older watch takes no touches through Universal HID.
		if os.Name != "iOS" && (os.Name != "watchOS" || iosMajor(os.Version) < 26) {
			continue
		}
		for _, s := range sims {
			form := iosForm(s.Name)
			if os.Name == "watchOS" {
				form = FormWatch
			}
			screens = append(screens, Screen{
				Kind:     KindSimulator,
				Platform: PlatformIOS,
				ID:       s.UDID,
				Name:     s.Name,
				Model:    s.DeviceType[strings.LastIndex(s.DeviceType, ".")+1:],
				OS:       os,
				State:    simState(s.State),
				Form:     form,
				data:     s.DataPath,
			})
		}
	}
	sortDevices(screens)
	return screens, nil
}

// DeviceKit profiles with an Action button (page 11, usage 45). A simulator
// can be renamed, so match its device type rather than its display name.
func hasActionButton(model string) bool {
	switch model {
	case "iPhone-15-Pro", "iPhone-15-Pro-Max",
		"iPhone-16", "iPhone-16-Plus", "iPhone-16-Pro", "iPhone-16-Pro-Max", "iPhone-16e",
		"iPhone-17", "iPhone-17-Pro", "iPhone-17-Pro-Max", "iPhone-17e", "iPhone-Air",
		"iPhone-18-Pro", "iPhone-18-Pro-Max":
		return true
	}
	return false
}

// runtimeOS reads "com.apple.CoreSimulator.SimRuntime.iOS-27-1" as iOS 27.1.
// A runtime made for one device ("iOS-27-2-iPhone19-4", the Duo's) ends
// with that device's model, which isn't part of the version.
func runtimeOS(id string) OS {
	name := id[strings.LastIndex(id, ".")+1:]
	platform, rest, ok := strings.Cut(name, "-")
	if !ok {
		return OS{Name: name}
	}
	var version []string
	for _, part := range strings.Split(rest, "-") {
		if part == "" || strings.Trim(part, "0123456789") != "" {
			break
		}
		version = append(version, part)
	}
	return OS{Name: platform, Version: strings.Join(version, ".")}
}

func simState(s string) ScreenState {
	switch s {
	case "Booted":
		return StateBooted
	case "Booting":
		return StateBooting
	case "Shutting Down":
		return StateShuttingDown
	}
	return StateShutdown
}

// iosForm is a simulator's shape from its name: iPads are tablets, and
// the foldable iPhones say so in theirs.
func iosForm(name string) Form {
	switch {
	case strings.HasPrefix(name, "iPad"):
		return FormTablet
	case strings.HasPrefix(name, "Apple Watch"):
		return FormWatch
	case strings.Contains(name, "Duo") || strings.Contains(name, "Fold"):
		return FormFoldable
	}
	return FormPhone
}

// streamIOS runs `repogo simcap` for the device: this binary again, so the
// private SimulatorKit it loads can crash only this view. It only captures:
// the input all goes to the simulator's one input process.
func streamIOS(ctx context.Context, c *controller, framed *framer, input *inputQueue) error {
	defer c.sim.hold(ctx)()
	err := streamChild(ctx, c, framed.child, framed.pace, input, c.captureArgs(), nil)
	if err != nil && ctx.Err() == nil {
		// The capture leaves with its simulator, which the phone has a screen for.
		if d, missing := find(ctx, c.d.ID); missing == nil && !d.Booted() {
			return ErrNotRunning
		}
	}
	return err
}

func (c *controller) captureArgs() []string {
	args := []string{"simcap", c.d.ID}
	if c.universalHID() {
		args = append(args, "universal")
	}
	return args
}

// universalHID reports whether the device takes touches and keys through
// Universal HID: iOS 26 and later ignore the Indigo messages for those that
// older runtimes take (checked on 26.5 with Xcode 27.2).
func (c *controller) universalHID() bool {
	return c.d.Platform == PlatformIOS && iosMajor(c.d.OS.Version) >= 26
}

func (c *controller) readIOS(ctx context.Context) State {
	ui := func(option string) string {
		out, _ := c.simctl(ctx, "ui", c.d.ID, option)
		return strings.TrimSpace(string(out))
	}
	var s State
	// A watch's appearance, text size and contrast can't be read or set.
	if c.d.Form == FormWatch {
		return s
	}
	if v := Appearance(ui("appearance")); v == AppearanceLight || v == AppearanceDark {
		s.Appearance = &v
	}
	if v := ContentSize(ui("content_size")); v.valid() {
		s.ContentSize = &v
	}
	if v := ui("increase_contrast"); v != "" {
		s.Contrast = ptr(v == "enabled")
	}
	if c.d.Form == FormFoldable {
		if pose, ok := iosPose(ctx, c.d.ID); ok {
			s.Pose = &pose
		}
	}
	return s
}

// iosPose is which of a foldable simulator's panels is lit, as devicectl
// lists them: the primary (the cover) is closed, the other open. It can't
// tell book or laptop from open: mergePose keeps those.
func iosPose(ctx context.Context, id string) (Pose, bool) {
	out, err := run(ctx, "xcrun", "devicectl", "device", "info", "displays", "--device", id, "-j", "-", "-q")
	if err != nil {
		return "", false
	}
	return poseOfDisplays(out)
}

// poseOfDisplays reads devicectl's display list: the one lit panel's pose.
func poseOfDisplays(out []byte) (Pose, bool) {
	var answer struct {
		Result struct {
			Displays []struct {
				Active  bool `json:"active"`
				Primary bool `json:"primary"`
				Type    struct {
					Integrated *struct{} `json:"integrated"`
				} `json:"type"`
			} `json:"displays"`
		} `json:"result"`
	}
	if json.Unmarshal(out, &answer) != nil {
		return "", false
	}
	integrated, lit, primaryLit := 0, 0, false
	for _, d := range answer.Result.Displays {
		if d.Type.Integrated == nil {
			continue
		}
		integrated++
		if d.Active {
			lit++
			primaryLit = d.Primary
		}
	}
	if integrated < 2 || lit != 1 {
		return "", false
	}
	if primaryLit {
		return PoseClosed, true
	}
	return PoseOpen, true
}

// mergePose is the pose a read shows, keeping the half-open one the host
// set (book, laptop) while the open panel stays lit: the panels can't say.
func mergePose(read *Pose, set *Pose) *Pose {
	if read == nil {
		return set
	}
	if *read == PoseOpen && set != nil && *set != PoseClosed {
		return set
	}
	return read
}

// poseCheck is how often an agent's reads ask devicectl for the pose.
const poseCheck = time.Second

// refreshPose reads a foldable simulator's pose again, at most once a
// poseCheck, so a fold made in Simulator.app or Xcode shows.
func (c *controller) refreshPose(ctx context.Context) {
	if c.d.Platform != PlatformIOS || c.d.Form != FormFoldable {
		return
	}
	c.mu.Lock()
	due := time.Since(c.agent.poseReadAt) >= poseCheck
	if due {
		c.agent.poseReadAt = time.Now()
	}
	c.mu.Unlock()
	if !due {
		return
	}
	if pose, ok := iosPose(ctx, c.d.ID); ok {
		c.update(func(st *State) { st.Pose = mergePose(&pose, st.Pose) })
	}
}

func (c *controller) simctl(ctx context.Context, args ...string) ([]byte, error) {
	return run(ctx, "xcrun", append([]string{"simctl"}, args...)...)
}

func (c *controller) setIOS(ctx context.Context, s Settings) error {
	id := c.d.ID
	if v := s.Appearance; v != nil {
		if _, err := c.simctl(ctx, "ui", id, "appearance", string(*v)); err != nil {
			return err
		}
		c.update(func(st *State) { st.Appearance = ptr(*v) })
	}
	if v := s.ContentSize; v != nil {
		if _, err := c.simctl(ctx, "ui", id, "content_size", string(*v)); err != nil {
			return err
		}
		c.update(func(st *State) { st.ContentSize = ptr(*v) })
	}
	if v := s.Contrast; v != nil {
		if _, err := c.simctl(ctx, "ui", id, "increase_contrast", map[bool]string{true: "enabled", false: "disabled"}[*v]); err != nil {
			return err
		}
		c.update(func(st *State) { st.Contrast = ptr(*v) })
	}
	if v := s.StatusBar; v != nil {
		args := []string{"status_bar", id, "clear"}
		if *v {
			args = []string{"status_bar", id, "override", "--time", "9:41", "--dataNetwork", "wifi",
				"--wifiMode", "active", "--wifiBars", "3", "--cellularMode", "active", "--cellularBars", "4",
				"--batteryState", "charged", "--batteryLevel", "100", "--operatorName", ""}
		}
		if _, err := c.simctl(ctx, args...); err != nil {
			return err
		}
		c.update(func(st *State) { st.StatusBar = ptr(*v) })
	}
	if v := s.SlowAnimations; v != nil {
		if err := c.command(ctx, capture.Input{Action: capture.ActionSlowAnimations, Value: onOff(*v)}); err != nil {
			return err
		}
		c.update(func(st *State) { st.SlowAnimations = ptr(*v) })
	}
	if v := s.OnscreenKeyboard; v != nil {
		if err := c.command(ctx, capture.Input{Action: capture.ActionKeyboard, Value: onOff(*v)}); err != nil {
			return err
		}
		c.update(func(st *State) { st.OnscreenKeyboard = ptr(*v) })
	}
	if v := s.Pose; v != nil {
		c.mu.Lock()
		same := c.state.Pose != nil && *c.state.Pose == *v
		turns := *c.turnsLocked()
		if c.heldTurns != nil {
			turns = *c.heldTurns
		}
		fold, laid := foldTo(*v, turns, c.laid)
		c.mu.Unlock()
		if !same {
			c.moving()
		}
		if err := c.command(ctx, capture.Input{Action: capture.ActionFold, Value: fold}); err != nil {
			return err
		}
		// Again once the simulator took it: starting a view for the command
		// can take seconds, which mustn't count toward the fold showing.
		if !same {
			c.moving()
		}
		c.mu.Lock()
		c.laid = laid
		c.mu.Unlock()
		c.update(func(st *State) { st.Pose = ptr(*v) })
		c.readHeld(ctx)
	}
	return nil
}

// readHeld asks how the simulator is held, and sends the view if that changed.
func (c *controller) readHeld(ctx context.Context) {
	now, ok := deviceOrientation(ctx, c.d.ID)
	if !ok {
		return
	}
	held := slices.Index(leftward, now)
	c.mu.Lock()
	same := c.heldTurns != nil && *c.heldTurns == held
	c.mu.Unlock()
	if !same {
		c.change(func() { c.heldTurns = &held })
	}
}

func (c *controller) rotateIOS(ctx context.Context, t Turn) error {
	c.moving()
	c.mu.Lock()
	foldable := c.foldable || c.d.Form == FormFoldable
	c.mu.Unlock()
	// Xcode's own command where it turns the device: it reads the real
	// orientation first, so a turn made outside the app is counted. A
	// foldable takes it and stays put, and an older Xcode hasn't got it.
	now, known := deviceOrientation(ctx, c.d.ID)
	if !foldable {
		if known {
			next := turn(now, t)
			was := c.aimAt(next)
			_, err := run(ctx, "xcrun", "devicectl", "device", "orientation", "set", "--device", c.d.ID,
				orientationNames[next])
			if err == nil {
				c.turnedTo(next)
				c.readHeld(ctx)
				return nil
			}
			c.missed(was)
		}
	}
	// Else through simcap: Device Hub's control on iOS 26, and before it
	// Simulator.app's own event, which needs Simulator.app running.
	if !c.universalHID() && exec.Command("pgrep", "-xq", "Simulator").Run() != nil {
		return errors.New("Open Simulator on the Mac to rotate.")
	}
	c.mu.Lock()
	if known {
		now = onPanel(now, c.native)
	} else {
		now = c.orientation
	}
	c.mu.Unlock()
	next := turn(now, t)
	was := c.aimAt(next)
	if err := c.command(ctx, capture.Input{Action: capture.ActionRotate, Value: strconv.Itoa(next)}); err != nil {
		c.missed(was)
		return err
	}
	c.turnedTo(next)
	c.readHeld(ctx)
	return nil
}

// aimAt turns the video to where a rotate under way will end, from its
// first frame, and returns the rotation it was at; a display simcap reports
// says so too, later, and sets it right if not.
func (c *controller) aimAt(orientation int) (was int) {
	var views []*liveView
	var turn capture.Input
	c.change(func() {
		was, c.rotation = c.rotation, iosRotation(orientation)
		views, turn = slices.Clone(c.views), c.turnInput()
	})
	if c.sim != nil {
		c.sim.turn(turn)
	}
	for _, v := range views {
		v.forward(turn)
	}
	return was
}

// missed turns the video back: the rotate failed.
func (c *controller) missed(was int) {
	c.change(func() { c.rotation = was })
	c.showTurn()
}

// turnedTo records the device's new orientation and has the phone shown it:
// a still screen (a Home screen that doesn't turn) sent no frame of the turn.
func (c *controller) turnedTo(orientation int) {
	c.mu.Lock()
	c.orientation = orientation
	c.mu.Unlock()
	c.showTurn()
}

// orientationNames are the UIDeviceOrientations as devicectl names them.
var orientationNames = map[int]string{1: "portrait", 2: "portraitUpsideDown", 3: "landscapeLeft", 4: "landscapeRight"}

// deviceOrientation asks devicectl how the device is held; false when this
// Xcode can't say, or it lies flat.
func deviceOrientation(ctx context.Context, id string) (int, bool) {
	out, err := run(ctx, "xcrun", "devicectl", "device", "orientation", "get", "--device", id)
	if err != nil {
		return 0, false
	}
	return parseOrientation(string(out))
}

// parseOrientation reads devicectl's "Current Device Orientation: landscapeLeft".
func parseOrientation(out string) (int, bool) {
	_, name, found := strings.Cut(out, "Device Orientation:")
	if !found {
		return 0, false
	}
	name, _, _ = strings.Cut(strings.TrimSpace(name), "\n")
	for orientation, known := range orientationNames {
		if known == strings.TrimSpace(name) {
			return orientation, true
		}
	}
	return 0, false
}

func (c *controller) locationIOS(ctx context.Context, at *Coordinate) error {
	if at == nil {
		_, err := c.simctl(ctx, "location", c.d.ID, "clear")
		return err
	}
	_, err := c.simctl(ctx, "location", c.d.ID, "set", fmt.Sprintf("%f,%f", at.Lat, at.Lon))
	return err
}

func (c *controller) pushIOS(ctx context.Context, payload []byte, bundle string) error {
	args := []string{"simctl", "push", c.d.ID}
	if bundle != "" {
		args = append(args, bundle)
	}
	_, err := runInput(ctx, string(payload), "xcrun", append(args, "-")...)
	return err
}

func (c *controller) screenshotIOS(ctx context.Context) ([]byte, error) {
	return c.screenshotIOSAs(ctx, "jpeg")
}

// screenshotIOSAs is the active panel's screenshot as kind: jpeg or png.
func (c *controller) screenshotIOSAs(ctx context.Context, kind string) ([]byte, error) {
	// simctl takes "-" for stdout but writes a file named "-", so it
	// writes a temporary file instead.
	dir, err := os.MkdirTemp("", "simshot")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "shot."+kind)
	// The panel the stream shows: left to simctl, a foldable's shot is
	// its outer screen, black while it's open.
	args := []string{"io", c.d.ID, "screenshot", "--type=" + kind}
	c.mu.Lock()
	if c.activeScreen != 0 {
		args = append(args, "--display="+strconv.FormatUint(uint64(c.activeScreen), 10))
	}
	c.mu.Unlock()
	if _, err := c.simctl(ctx, append(args, path)...); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

// typeIOS types text in order: runs a US keyboard has keys for as keys,
// the rest (an emoji, an accent) through the pasteboard and ⌘V.
func (c *controller) typeIOS(ctx context.Context, text string, device func(capture.Input) error) error {
	for _, run := range splitTypeable(text) {
		if run.keys {
			if err := device(capture.Input{Action: capture.ActionText, Value: run.text}); err != nil {
				return err
			}
			continue
		}
		if _, err := runInput(ctx, run.text, "xcrun", "simctl", "pbcopy", c.d.ID); err != nil {
			continue
		}
		if err := device(capture.Input{Action: capture.ActionPasteKeys}); err != nil {
			return err
		}
	}
	return nil
}

type textRun struct {
	text string
	keys bool
}

func splitTypeable(text string) []textRun {
	var runs []textRun
	for _, r := range text {
		keys := capture.Typeable(r)
		if n := len(runs); n > 0 && runs[n-1].keys == keys {
			runs[n-1].text += string(r)
			continue
		}
		runs = append(runs, textRun{string(r), keys})
	}
	return runs
}

// upright is how far, clockwise, the phone turns a framebuffer whose screen
// CoreDevice reports at "rot<degrees>" to show it upright: the same amount
// (checked on an iPhone Duo's inner panel, rot90), as -180 to 180.
func upright(degrees int) int {
	switch ((degrees % 360) + 360) % 360 {
	case 90:
		return 90
	case 180:
		return 180
	case 270:
		return -90
	}
	return 0
}

// iosRotation is how far the phone turns simcap's video, which stays in the
// device's portrait framebuffer while the screen inside it turns.
func iosRotation(orientation int) int {
	switch orientation {
	case 2:
		return 180
	case 3:
		return -90
	case 4:
		return 90
	}
	return 0
}

// orientationAt is the UIDeviceOrientation of a device whose display simcap
// reports turned by degrees: what a rotate to it reports back.
func orientationAt(degrees int) int {
	switch ((degrees % 360) + 360) % 360 {
	case 90:
		return 4
	case 180:
		return 2
	case 270:
		return 3
	}
	return 1
}

// leftward is the UIDeviceOrientations in the order turning left goes:
// portrait, landscape left, upside down, landscape right.
var leftward = []int{1, 3, 2, 4}

// onPanel is the orientation of a panel mounted native degrees clockwise in a
// device held at orientation: what simcap turns by. A Duo's inner one is on
// its side, so it's a quarter off the device.
func onPanel(orientation, native int) int {
	return leftward[((slices.Index(leftward, orientation)+native/90)%4+4)%4]
}

// turn is the orientation after rotating the device left or right a quarter.
func turn(orientation int, dir Turn) int {
	i := max(slices.Index(leftward, orientation), 0)
	if dir == TurnRight {
		return leftward[(i+3)%4]
	}
	return leftward[(i+1)%4]
}

func iosMajor(version string) int {
	major, _, _ := strings.Cut(version, ".")
	n, _ := strconv.Atoi(major)
	return n
}
