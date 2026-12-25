package screens

import (
	"context"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/screens/capture"
	"github.com/repogoapp/host/internal/screens/emulator"
)

// A foldable's pose as the device itself reports it, so a fold made anywhere
// (Simulator.app, Device Hub, Android Studio, adb, another agent) reaches
// whoever has it open. A simulator's hinge comes through simcap, an
// emulator's from its control port.

// panelLights is how long after the hinge stops the other panel may take to light.
const panelLights = 1500 * time.Millisecond

// hingeAt takes where a simulator's hinge came to rest, in degrees. Shut and
// flat are plain. In between, which panel lights depends on the way there, not
// the angle alone, so the lit panel says whether it's shut or half open; the
// cover may be about to go dark, so it's believed only once it hasn't.
func (c *controller) hingeAt(angle float64) {
	c.mu.Lock()
	c.hinge = angle
	cover := c.cover
	c.mu.Unlock()
	switch {
	case angle >= 180:
		c.folded(PoseOpen)
	case angle <= 0:
		c.folded(PoseClosed)
	case cover:
		time.AfterFunc(panelLights, c.panelLit)
	default:
		c.folded(PoseBook)
	}
}

// panelLit shows the pose the lit panel makes of a hinge part way. One shut or
// flat says so itself: a panel lit then is ahead of the hinge's next report.
func (c *controller) panelLit() {
	c.mu.Lock()
	angle, cover := c.hinge, c.cover
	c.mu.Unlock()
	switch {
	case angle <= 0 || angle >= 180:
	case cover:
		c.folded(PoseClosed)
	default:
		c.folded(PoseBook)
	}
}

// folded shows the pose the device says it's in. PoseBook stands for half
// open either way: held sideways that's a laptop, and one the host already
// calls either keeps its name.
func (c *controller) folded(p Pose) {
	c.mu.Lock()
	was := c.state.Pose
	same := was != nil && (*was == p || p == PoseBook && *was == PoseLaptop)
	c.mu.Unlock()
	if same {
		return
	}
	c.change(func() {
		held := c.turnsLocked()
		if c.heldTurns != nil {
			held = c.heldTurns
		}
		if p == PoseBook && *held%2 == 1 {
			p = PoseLaptop
		}
		c.state.Pose = &p
		if p == PoseOpen || p == PoseClosed {
			c.laid = false
		}
	})
	if c.d.Platform == PlatformAndroid {
		c.restartRecorder()
	}
}

// followPosture shows an emulator's folds until ctx ends: how it is now,
// then each change.
func (c *controller) followPosture(ctx context.Context, port int) {
	endpoint, err := emulator.Find(port)
	if err != nil {
		return
	}
	_ = emulator.Dial(endpoint).Stream(ctx, "streamNotification", nil, func(m []byte) error {
		switch emulator.ParsePosture(m) {
		case emulator.PostureClosed:
			c.folded(PoseClosed)
		case emulator.PostureHalfOpened, emulator.PostureTent:
			c.folded(PoseBook)
		case emulator.PostureOpened:
			c.folded(PoseOpen)
		}
		return nil
	})
}

// foldTo is what simcap folds to for a pose, from how the device is held in
// quarter turns, and whether that laid it on its side for a laptop. Folding
// leaves it held as it was, either way up: only a laptop held upright is laid
// down, back upright once it opens, and a book on its side stood up.
func foldTo(p Pose, turns int, laid bool) (fold string, nowLaid bool) {
	sideways := turns%2 == 1
	switch {
	case p == PoseLaptop && !sideways:
		return string(p), true
	case p == PoseLaptop:
		return capture.FoldHalf, laid
	case p == PoseBook && !sideways:
		return capture.FoldHalf, false
	case p == PoseOpen && laid && sideways:
		return capture.FoldOpenUpright, false
	}
	return string(p), false
}

// androidPose is the pose Android's device state names, held at quarter turns:
// half open, the hinge runs up and down in a book and across in a laptop.
func androidPose(state string, turns int) Pose {
	switch {
	case strings.Contains(state, "CLOSED"):
		return PoseClosed
	case strings.Contains(state, "HALF_OPENED") && turns%2 == 1:
		return PoseLaptop
	case strings.Contains(state, "HALF_OPENED"):
		return PoseBook
	}
	return PoseOpen
}

// foldTurn is the turn that goes with what foldTo says, which simcap makes
// itself: a laptop laid on its side, a book or an opened laptop stood upright.
func foldTurn(to string, turns int) (Turn, bool) {
	switch {
	case to == string(PoseLaptop):
		return TurnLeft, true
	case to != string(PoseBook) && to != capture.FoldOpenUpright:
		return "", false
	case turns == 3:
		return TurnLeft, true
	}
	return TurnRight, true
}
