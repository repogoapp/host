package screens

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/screens/capture"
)

type mediaStream struct {
	ready  StreamReady
	phone  Phone
	framed *framer
	reply  func(any) error
	input  <-chan StreamInput

	// id increases across both kinds of switch. Only a change of capture
	// process leaves a selection for the outer loop.
	id   int
	next *SelectScreenInput
}

func (c *controller) iosSimulator() bool {
	return c.d.Kind == KindSimulator && c.sim != nil
}

func (ready *StreamReady) offer(req StreamRequest, c *controller) {
	if !req.Switchable || req.AudioOnly || req.Share != "" {
		return
	}
	mac := c.d.Kind == KindDisplay && c.d.Platform == PlatformMacOS
	ready.SwitchDesktop = req.SwitchDesktop && hasOwnDisplay && displayNeedsPassword && (mac || c.iosSimulator())
	ready.Switchable = c.iosSimulator() || ready.SwitchDesktop
}

func (s *mediaStream) checkSwitch(from *controller, pick *SelectScreenInput) error {
	if !s.ready.SwitchDesktop || pick.ID <= s.id || pick.ID > 1<<31-1 || pick.Screen == "" {
		return errInvalid.Errorf("invalid screen selection")
	}
	if from.iosSimulator() && pick.Screen == DisplayID {
		if pick.Password == "" {
			return newError(errkind.Denied, ErrorAuthRequired, "This display needs your login password.")
		}
		return nil
	}
	if from.d.Kind != KindDisplay || pick.Screen == DisplayID || pick.Password != "" {
		return errInvalid.Errorf("select an iOS simulator")
	}
	return nil
}

// A desktop only reaches this point after Screen Sharing accepts its login.
func (s *mediaStream) announce(c *controller) error {
	if s.id == 0 {
		return s.reply(StreamMessage{Type: "ready", Ready: &s.ready})
	}
	c.mu.Lock()
	selected := StreamSelected{ID: s.id, Screen: c.d.ID, Controls: c.controls(), Buttons: c.buttons()}
	c.mu.Unlock()
	return s.reply(StreamMessage{Type: "selected", Selected: &selected})
}

var errSimulatorClosed = errors.New("the simulator stream closed")

// The child marks each boundary in its pipe after draining the encoder.
func (s *mediaStream) streamSimulators(ctx context.Context, c *controller) error {
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	child, err := startChild(run, c.captureArgs())
	if err != nil {
		return err
	}
	defer s.framed.pace.attach(child.send, bitrates(KindSimulator))()
	events := make(chan sourceEvent)
	read := make(chan error, 1)
	go func() {
		deliver := func(e sourceEvent) error {
			select {
			case events <- e:
				return nil
			case <-run.Done():
				return run.Err()
			}
		}
		read <- readFrames(child.out, func(frame []byte) error {
			return deliver(sourceEvent{frame: frame})
		}, func(msg []byte) { _ = deliver(sourceEvent{message: msg}) })
		close(events)
	}()
	err = s.routeSimulators(run, c, child.send, events)
	cancel()
	_ = child.stdin.Close()
	readErr := <-read
	why := child.finish()
	// A closed input is a normal hangup. Only a child that closed its
	// output first can have a capture error to report.
	if ctx.Err() != nil || err != errSimulatorClosed {
		return err
	}
	if why != nil {
		return why
	}
	if readErr != nil {
		return readErr
	}
	return err
}

type sourceEvent struct {
	message, frame []byte
}

// A binding owns its input queue. A held finger or key is released through
// that simulator's input helper even if the next one is already showing.
func (c *controller) bindSimulator(ctx context.Context, send func(capture.Input) error) (*inputQueue, func()) {
	release := c.sim.hold(ctx)
	var mu sync.Mutex
	attached := true
	forward := func(in capture.Input) error {
		mu.Lock()
		defer mu.Unlock()
		if !attached {
			return ErrNotStreaming
		}
		return send(in)
	}
	remove := c.open(forward)
	q := newInputQueue()
	go func() {
		defer release()
		c.serve(ctx, q, c.devicePath(ctx, forward))
	}()
	return q, func() {
		remove()
		mu.Lock()
		attached = false
		mu.Unlock()
		q.close()
	}
}

// A select is an ordered input barrier. Until the child's matching marker,
// drain the old picture and let no later input through to the old device.
func (s *mediaStream) routeSimulators(ctx context.Context, c *controller, send func(capture.Input) error, events <-chan sourceEvent) error {
	m := c.m
	queue, detach := c.bindSimulator(ctx, send)
	defer func() {
		if detach != nil {
			detach()
		}
	}()
	var next *controller
	var timeout <-chan time.Time
	commands := s.input
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timeout:
			return errors.New("the simulator didn't switch screens")
		case in, ok := <-commands:
			if !ok {
				return nil
			}
			if s.framed.pace.feedback(in, s.reply) {
				continue
			}
			pick := in.SelectScreen
			if pick == nil {
				c.enqueue(queue, in)
				continue
			}
			if pick.Screen == DisplayID && s.ready.SwitchDesktop {
				s.next = pick
				return nil
			}
			if pick.ID <= s.id || pick.ID > 1<<31-1 || pick.Screen == "" || pick.Screen == DisplayID || pick.Password != "" {
				return errInvalid.Errorf("invalid simulator selection")
			}
			target, _, err := m.lookup(ctx, pick.Screen)
			if err != nil {
				return err
			}
			if !target.iosSimulator() {
				return errInvalid.Errorf("select an iOS simulator")
			}
			detach()
			next, s.id, detach, commands = target, pick.ID, nil, nil
			timeout = time.After(5 * time.Second)
			if err := send(capture.Input{Action: capture.ActionSelect, ID: s.id, Value: next.d.ID, Universal: next.universalHID()}); err != nil {
				return err
			}
		case e, ok := <-events:
			if !ok {
				return errSimulatorClosed
			}
			if e.frame != nil {
				if err := s.framed.child(e.frame); err != nil {
					return err
				}
				continue
			}
			var marker struct {
				Selected int    `json:"selected"`
				Error    string `json:"selection_error"`
			}
			if err := json.Unmarshal(e.message, &marker); err != nil {
				return err
			}
			if marker.Error != "" {
				return errors.New(marker.Error)
			}
			if marker.Selected == 0 {
				c.fromSimcap(e.message)
				continue
			}
			if next == nil || marker.Selected != s.id {
				return errors.New("unexpected simulator selection")
			}
			c, next, commands, timeout = next, nil, s.input, nil
			queue, detach = c.bindSimulator(ctx, send)
			if err := s.announce(c); err != nil {
				return err
			}
		}
	}
}
