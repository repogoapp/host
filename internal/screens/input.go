package screens

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/screens/capture"
)

// Agents' input to a screen: on iOS through the simulator's input process
// (simInput), as a live view's; on Android as `input` commands over adb.

// press runs inputs as a live view would, through one input path;
// c.agent.lock held. Even one that fails partway may have changed the screen.
func (c *controller) press(ctx context.Context, inputs ...StreamInput) error {
	path, err := c.inputPath(ctx)
	if err != nil {
		return err
	}
	defer c.screenChanged()
	for _, in := range inputs {
		if err := c.send(ctx, path, in); err != nil {
			return err
		}
	}
	return nil
}

// send runs one input as a live view would, through path.
func (c *controller) send(ctx context.Context, path func(capture.Input) error, in StreamInput) error {
	items := c.translate(in)
	if len(items) == 0 {
		return ErrUnsupported
	}
	for _, it := range items {
		var err error
		if it.host != nil {
			err = it.host(ctx, path)
		} else if it.device.Button == string(ButtonAction) {
			// An agent may inspect the screen as soon as the hold finishes.
			_, err = c.commandVia(ctx, path, it.device)
		} else {
			err = path(it.device)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// gesture touches down at the first point, moves through the rest over ms,
// and lifts; c.agent.lock held.
func (c *controller) gesture(ctx context.Context, points []Point, ms int) error {
	if c.d.Platform == PlatformAndroid {
		return c.androidGesture(ctx, points, ms)
	}
	size, err := c.screenSize(ctx)
	if err != nil {
		return err
	}
	path, err := c.inputPath(ctx)
	if err != nil {
		return err
	}
	// Every point is checked before the finger goes down, so none is left down.
	for _, p := range points {
		if x, y := p.X/size.X, p.Y/size.Y; x < 0 || x > 1 || y < 0 || y > 1 {
			return errInvalid.Errorf("%.0f, %.0f is off the %.0f×%.0f screen", p.X, p.Y, size.X, size.Y)
		}
	}
	// A finger that went down has changed the screen, whatever happens after.
	defer c.screenChanged()
	at := points[0]
	touch := func(phase TouchPhase, p Point) error {
		at = p
		return c.send(ctx, path, StreamInput{Touch: &TouchInput{Phase: phase, X: p.X / size.X, Y: p.Y / size.Y}})
	}
	if err := touch(TouchDown, points[0]); err != nil {
		return err
	}
	if len(points) == 1 {
		time.Sleep(60 * time.Millisecond)
	} else {
		from, to := points[0], points[len(points)-1]
		steps := max(ms/16, 2)
		for i := 1; i <= steps; i++ {
			time.Sleep(time.Duration(ms/steps) * time.Millisecond)
			f := float64(i) / float64(steps)
			if err := touch(TouchMove, Point{X: from.X + (to.X-from.X)*f, Y: from.Y + (to.Y-from.Y)*f}); err != nil {
				touch(TouchUp, at)
				return err
			}
		}
	}
	return touch(TouchUp, points[len(points)-1])
}

// screenSize is the screen's width and height in the device's units, from
// the last read, or a new one; c.agent.lock held.
func (c *controller) screenSize(ctx context.Context) (Point, error) {
	read := c.lastRead()
	if read == nil {
		r, err := c.readElements(ctx)
		if err != nil {
			return Point{}, err
		}
		read = &r
	}
	if read.Width < 1 || read.Height < 1 {
		return Point{}, errors.New("the screen's size isn't known: is an app open?")
	}
	return Point{X: read.Width, Y: read.Height}, nil
}

// inputPath is where the device's input goes for one action, ready to take
// it: a simulator's input process, or the emulator's `input` command.
func (c *controller) inputPath(ctx context.Context) (func(capture.Input) error, error) {
	if c.sim == nil {
		return c.androidPath(ctx), nil
	}
	// It says which panel shows before it says it's ready: touches before
	// that may go to the wrong one.
	if _, err := c.sim.running(ctx); err != nil {
		return nil, err
	}
	return func(in capture.Input) error { return c.sim.send(ctx, in) }, nil
}

// closeAgent stops what agents started on the screen: it shut down. It
// waits for an action under way, so what that starts is stopped too, and
// nothing starts after.
func (c *controller) closeAgent() {
	c.agent.lock.Lock()
	defer c.agent.lock.Unlock()
	c.mu.Lock()
	c.agent.closed = true
	r := c.agent.recording
	c.agent.recording = nil
	c.screenChangedLocked()
	c.mu.Unlock()
	if r != nil {
		r.stop()
	}
	if c.sim != nil {
		c.sim.close()
	}
	if c.agent.android != nil {
		c.agent.android.close()
		c.agent.android = nil
	}
}

// androidPath runs the device input as the emulator's `input` command.
func (c *controller) androidPath(ctx context.Context) func(capture.Input) error {
	w, h := c.screen(ctx)
	return func(in capture.Input) error {
		var lines []string
		switch {
		case in.Action == capture.ActionText:
			lines = androidText(in.Value)
		case in.Key != nil:
			if !in.Key.Down {
				return nil
			}
			if line := androidKey(in.Key.Keysym); line != "" {
				lines = []string{line}
			}
		default:
			if line := androidCommand(in, w, h); line != "" {
				lines = []string{line}
			}
		}
		if len(lines) == 0 {
			return ErrUnsupported
		}
		_, err := c.shell(ctx, strings.Join(lines, "; "))
		return err
	}
}

// androidGesture is a tap or a swipe as one `input` command, in pixels.
func (c *controller) androidGesture(ctx context.Context, points []Point, ms int) error {
	w, h := c.screen(ctx)
	px := func(p Point) (int, int, error) {
		x, y := int(math.Round(p.X)), int(math.Round(p.Y))
		if x < 0 || y < 0 || (w > 0 && x >= w) || (h > 0 && y >= h) {
			return 0, 0, errInvalid.Errorf("%d, %d is off the %d×%d screen", x, y, w, h)
		}
		return x, y, nil
	}
	x1, y1, err := px(points[0])
	if err != nil {
		return err
	}
	command := fmt.Sprintf("input tap %d %d", x1, y1)
	if len(points) > 1 {
		x2, y2, err := px(points[len(points)-1])
		if err != nil {
			return err
		}
		command = fmt.Sprintf("input swipe %d %d %d %d %d", x1, y1, x2, y2, ms)
	}
	defer c.screenChanged()
	_, err = c.shell(ctx, command)
	return err
}
