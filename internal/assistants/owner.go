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

// ownership is which device started each session, whose mic it hears. The
// session pauses, staying open and the device's, once the device leaves the
// Mac. It ends once (`finish`), however it ends. Its device is told of a
// pause, and of an end while it was away or leaving. Sessions started on the
// Mac, by an agent or by the command line are nobody's.
type ownership struct {
	mu    sync.Mutex
	grace time.Duration
	// shows is whether a device has this Mac's screen open; nil until set.
	shows func(device string) bool
	// pause pauses a session its device left; set by Run, which has the context.
	pause func(id, device string) error
	// left is told of each session its device left; nil until set.
	left    func(Left)
	by      map[string]owner
	pending map[string]*time.Timer
}

// owner is the device a session is, and the session itself, for its notice.
type owner struct {
	device  string
	session string
	// leaving is the device asking for the stop as it leaves the Mac, set
	// before the stop runs: the stop's own publish may finish it first.
	leaving bool
}

// Left is a session that paused, or ended, as the device that started it left
// the Mac.
type Left struct {
	Device    string
	Assistant string
	// Session is this session's own id, new after each pause, so each notice
	// stands alone.
	Session string
	// Paused is whether it's still open, its voice off.
	Paused bool
}

// WatchDevices gives the service the screens' view of which devices show
// this Mac; DeviceShows is then told of each change.
func (s *Service) WatchDevices(shows func(device string) bool) {
	s.owned.mu.Lock()
	s.owned.shows = shows
	s.owned.mu.Unlock()
}

// OnOwnerLeft tells fn of each session that paused or ended as its device left.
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
		if t := o.pending[id]; t != nil {
			t.Stop()
			delete(o.pending, id)
			s.log.Debug("assistants: its device is back, the pause is off", "assistant", id, "device", device)
		}
		if !open {
			o.pending[id] = time.AfterFunc(o.grace, func() { s.ownerGone(id, device) })
			s.log.Debug("assistants: its device left the Mac, pausing unless it's back", "assistant", id,
				"device", device, "within", o.grace)
		}
	}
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
	if t := o.pending[id]; t != nil {
		t.Stop()
		delete(o.pending, id)
	}
	showing := o.shows != nil && o.shows(device)
	if !showing {
		o.pending[id] = time.AfterFunc(o.grace, func() { s.ownerGone(id, device) })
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
	away := o.pending[id] != nil
	if away {
		o.pending[id].Stop()
		delete(o.pending, id)
	}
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

// leave pauses the session's voice as device leaves the Mac, telling the
// device if the session is its own and wasn't muted already. One not running
// stays as it is. One that can't be paused stops: it mustn't go on listening.
func (s *Service) leave(ctx context.Context, id, device string) (Assistant, error) {
	a, err := s.Get(ctx, id)
	if err != nil || a.State != Unavailable && !a.State.Active() {
		return a, err
	}
	wasMuted := a.State == Muted
	a, err = s.hush(ctx, id)
	if errors.Is(err, errNoSession) {
		return s.Get(ctx, id)
	}
	if err != nil {
		s.log.Warn("couldn't pause an assistant its device left, stopping it", "assistant", id, "err", err)
		s.leaving(id, device)
		return s.stop(ctx, id)
	}
	if wasMuted {
		return a, nil
	}
	s.log.Info("assistant paused: its device left", "assistant", id)
	s.tellPaused(id, device, a.Name)
	return a, nil
}

// hush turns the session's voice off, whether it's listening or muted.
func (s *Service) hush(ctx context.Context, id string) (Assistant, error) {
	asked := false
	return s.change(ctx, id, timeout, func(st State) bool { return asked && st != Listening },
		func(d driver, ctx context.Context) error {
			if !s.read(ctx, d).State.Active() {
				return errNoSession
			}
			// Before the press, as in Listen.
			s.pause(id, true)
			asked = true
			return d.hush(ctx)
		})
}

// tellPaused tells the device that its session paused as it left.
func (s *Service) tellPaused(id, device, name string) {
	o := &s.owned
	o.mu.Lock()
	by := o.by[id]
	owned := device != "" && by.device == device
	if owned {
		o.by[id] = owner{device: device, session: randhex.New(8)}
	}
	left := o.left
	o.mu.Unlock()
	if owned && left != nil {
		left(Left{Device: device, Assistant: name, Session: by.session, Paused: true})
	}
}

// ownerGone pauses the session if the device that started it still doesn't
// show the Mac and the session is still its.
func (s *Service) ownerGone(id, device string) {
	o := &s.owned
	o.mu.Lock()
	gone := o.by[id].device == device && (o.shows == nil || !o.shows(device))
	pause := o.pause
	o.mu.Unlock()
	if !gone || pause == nil {
		return
	}
	if err := pause(id, device); err != nil {
		s.log.Warn("couldn't pause or stop an assistant its device left", "assistant", id, "err", err)
		return
	}
	// The wait is over: an end from now on isn't the device's leaving.
	o.mu.Lock()
	if o.by[id].device == device && (o.shows == nil || !o.shows(device)) {
		delete(o.pending, id)
	}
	o.mu.Unlock()
}

// pausesWith makes ownerGone's pauses run under ctx, the service's own.
func (s *Service) pausesWith(ctx context.Context) {
	s.owned.mu.Lock()
	s.owned.pause = func(id, device string) error {
		_, err := s.leave(ctx, id, device)
		return err
	}
	s.owned.mu.Unlock()
}
