package assistants

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/randhex"
)

// ownerGrace is how long a session waits for the device that started it to
// show the Mac again: a reconnect closes its stream before opening the next.
const ownerGrace = 30 * time.Second

// ownership is which device started each session, whose mic it hears. Once it
// leaves the Mac the voice goes off, the assistant staying open and the
// device's. A session ends once (`finish`), and its device is told when that,
// or the voice going off, was for its leaving. Sessions started on the Mac, by
// an agent or by the command line are nobody's.
type ownership struct {
	mu    sync.Mutex
	grace time.Duration
	// shows is whether a device has this Mac's screen open; nil until set.
	shows func(device string) bool
	// leave is Service.leave under Run's context; nil until it runs.
	leave func(id, device string) error
	// left is told of each session its device left; nil until set.
	left func(Left)
	by   map[string]owner
	// pending is each session's wait for its device to come back.
	pending map[string]*time.Timer
}

// showing is whether the device has the Mac's screen open. Needs mu.
func (o *ownership) showing(device string) bool { return o.shows != nil && o.shows(device) }

// endWait stops the session's wait, if it has one. Needs mu.
func (o *ownership) endWait(id string) bool {
	t := o.pending[id]
	if t == nil {
		return false
	}
	t.Stop()
	delete(o.pending, id)
	return true
}

// owner is the device a session is, and the session itself, for its notice.
type owner struct {
	device  string
	session string
	// leaving is the device asking for the stop as it leaves the Mac, set
	// before the stop runs: the stop's own publish may finish it first.
	leaving bool
}

// Left is a session that stopped as the device that started it left the Mac.
type Left struct {
	Device    string
	Assistant string
	// Session is this session's own id, new after each stop, so each notice
	// stands alone.
	Session string
}

// WatchDevices gives the service the screens' view of which devices show
// this Mac; DeviceShows is then told of each change.
func (s *Service) WatchDevices(shows func(device string) bool) {
	s.owned.mu.Lock()
	s.owned.shows = shows
	s.owned.mu.Unlock()
}

// OnOwnerLeft tells fn of each session that stopped as its device left.
func (s *Service) OnOwnerLeft(fn func(Left)) {
	s.owned.mu.Lock()
	s.owned.left = fn
	s.owned.mu.Unlock()
}

// DeviceShows hears a device open this Mac's screen or close its last
// stream of it: closing starts the wait on its sessions, opening ends it,
// and asks macOS for access an assistant lacks (askAccess).
func (s *Service) DeviceShows(device string, open bool) {
	if open {
		s.askAccess(context.Background())
	}
	o := &s.owned
	o.mu.Lock()
	defer o.mu.Unlock()
	for id, by := range o.by {
		if by.device != device {
			continue
		}
		if waited := o.endWait(id); waited && open {
			s.log.Debug("assistants: its device is back", "assistant", id, "device", device)
		}
		if !open {
			s.waitFor(id, device)
			s.log.Debug("assistants: its device left the Mac, stopping unless it's back", "assistant", id,
				"device", device, "within", o.grace)
		}
	}
}

// waitFor gives the device the grace to show the Mac again. Needs owned.mu.
func (s *Service) waitFor(id, device string) {
	s.owned.pending[id] = time.AfterFunc(s.owned.grace, func() { s.ownerGone(id, device) })
}

// own records the session as the device's: a phone's start comes from its
// Remote Desktop, if not always while its stream is open (a start can land
// during a reconnect). One not showing the Mac yet gets the wait at once,
// which its stream opening ends.
func (s *Service) own(id, device string) {
	o := &s.owned
	o.mu.Lock()
	defer o.mu.Unlock()
	if device == "" {
		s.log.Debug("assistants: started, nobody's", "assistant", id)
		return
	}
	o.by[id] = owner{device: device, session: randhex.New(8)}
	o.endWait(id)
	showing := o.showing(device)
	if !showing {
		s.waitFor(id, device)
	}
	s.log.Debug("assistants: started by a device", "assistant", id, "device", device, "showing", showing)
}

// leaving marks the session as ending because device, its owner, is
// leaving the Mac; another device's stop marks nothing.
func (s *Service) leaving(id, device string) {
	o := &s.owned
	o.mu.Lock()
	defer o.mu.Unlock()
	if by, ok := o.by[id]; ok && device != "" && by.device == device {
		by.leaving = true
		o.by[id] = by
	}
}

// finish is the session's end, once. Its device hears of it if the session
// ended while the device was away (its wait running) or as it left.
func (s *Service) finish(id string) {
	o := &s.owned
	o.mu.Lock()
	by, owned := o.by[id]
	delete(o.by, id)
	away := o.endWait(id)
	tells := owned && (away || by.leaving)
	left := o.left
	o.mu.Unlock()
	if !owned {
		return
	}
	s.log.Debug("assistants: ended", "assistant", id, "device", by.device, "away", away,
		"leaving", by.leaving, "tells", tells)
	if tells && left != nil {
		if d, err := s.find(id); err == nil {
			left(Left{Device: by.device, Assistant: d.name(), Session: by.session})
		}
	}
}

// leave turns the session's voice off as device leaves the Mac, the assistant
// staying open, and tells the device if the session is its own and was still
// listening. One not running stays as it is. One whose voice won't go off is
// stopped: it mustn't go on listening.
func (s *Service) leave(ctx context.Context, id, device string) (Assistant, error) {
	a, err := s.Get(ctx, id)
	if err != nil || a.State != Unavailable && !a.State.Active() {
		return a, err
	}
	wasMuted, asked := a.State == Muted, false
	a, err = s.change(ctx, id, timeout, func(st State) bool { return asked && st != Listening },
		func(d driver, ctx context.Context) error {
			if !s.read(ctx, d).State.Active() {
				return errNoSession
			}
			// Before the press, as in Listen.
			s.pause(id, true)
			asked = true
			return d.leave(ctx)
		})
	switch {
	case errors.Is(err, errNoSession):
		return s.Get(ctx, id)
	case err != nil:
		s.log.Warn("couldn't turn off the voice of an assistant its device left, stopping it", "assistant", id, "err", err)
		s.leaving(id, device)
		return s.stop(ctx, id)
	case !wasMuted:
		s.log.Info("assistant's voice off: its device left", "assistant", id)
		s.tellLeft(id, device, a.Name)
	}
	return a, nil
}

// tellLeft tells the device that its session stopped as it left. Resumed, it's
// another session to it.
func (s *Service) tellLeft(id, device, name string) {
	o := &s.owned
	o.mu.Lock()
	by, left := o.by[id], o.left
	owned := device != "" && by.device == device
	if owned {
		o.by[id] = owner{device: device, session: randhex.New(8)}
	}
	o.mu.Unlock()
	if owned && left != nil {
		left(Left{Device: device, Assistant: name, Session: by.session})
	}
}

// ownerGone is the end of a session's wait: it's left if it's still the
// device's and the device still doesn't show the Mac.
func (s *Service) ownerGone(id, device string) {
	o := &s.owned
	gone := func() bool { return o.by[id].device == device && !o.showing(device) }
	o.mu.Lock()
	leave := o.leave
	if !gone() {
		leave = nil
	}
	o.mu.Unlock()
	if leave == nil {
		return
	}
	if err := leave(id, device); err != nil {
		s.log.Warn("couldn't stop an assistant its device left", "assistant", id, "err", err)
		return
	}
	// The wait is over: an end from now on isn't the device's leaving.
	o.mu.Lock()
	if gone() {
		delete(o.pending, id)
	}
	o.mu.Unlock()
}

// leavesWith makes ownerGone's leaves run under ctx, the service's own.
func (s *Service) leavesWith(ctx context.Context) {
	s.owned.mu.Lock()
	s.owned.leave = func(id, device string) error {
		_, err := s.leave(ctx, id, device)
		return err
	}
	s.owned.mu.Unlock()
}
