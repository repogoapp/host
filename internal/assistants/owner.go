package assistants

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"sync"
	"time"
)

// ownerGrace is how long a session waits for the device that started it to
// show the Mac again: a reconnect closes its stream before opening the next.
const ownerGrace = 30 * time.Second

// ownership is which device started each session: it hears that device's
// mic, so it stops once the device stops showing the Mac for the grace. It
// ends once (`finish`), however it ends, and tells its device if it ended
// while the device was away or leaving. Sessions started on the Mac, by an
// agent or by the command line are nobody's.
type ownership struct {
	mu    sync.Mutex
	grace time.Duration
	// shows is whether a device has this Mac's screen open; nil until set.
	shows func(device string) bool
	// stop ends an assistant's session; set by Run, which has the context.
	stop func(id string) error
	// left is told of each session that ended as its device left; nil until set.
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

// Left is a session that ended as the device that started it left the Mac.
type Left struct {
	Device    string
	Assistant string
	// Session is this session's own id, so each one's notice stands alone.
	Session string
}

// WatchDevices gives the service the screens' view of which devices show
// this Mac; DeviceShows is then told of each change.
func (s *Service) WatchDevices(shows func(device string) bool) {
	s.owned.mu.Lock()
	s.owned.shows = shows
	s.owned.mu.Unlock()
}

// OnOwnerLeft tells fn of each session that ended as its device left.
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
			s.log.Debug("assistants: its device is back, the stop is off", "assistant", id, "device", device)
		}
		if !open {
			o.pending[id] = time.AfterFunc(o.grace, func() { s.ownerGone(id, device) })
			s.log.Debug("assistants: its device left the Mac, stopping unless it's back", "assistant", id,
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
	session := make([]byte, 8)
	_, _ = rand.Read(session)
	o.by[id] = owner{device: device, session: hex.EncodeToString(session)}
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

// ownerGone stops the session if the device that started it still doesn't
// show the Mac and the session is still its; the stop's finish tells it.
func (s *Service) ownerGone(id, device string) {
	o := &s.owned
	o.mu.Lock()
	gone := o.by[id].device == device && (o.shows == nil || !o.shows(device))
	stop := o.stop
	o.mu.Unlock()
	if !gone || stop == nil {
		return
	}
	if err := stop(id); err != nil {
		s.log.Warn("couldn't stop an assistant its device left", "assistant", id, "err", err)
		return
	}
	s.log.Info("assistant stopped: the device that started it left", "assistant", id)
}

// stopsWith makes ownerGone's stops run under ctx, the service's own.
func (s *Service) stopsWith(ctx context.Context) {
	s.owned.mu.Lock()
	s.owned.stop = func(id string) error {
		_, err := s.Stop(ctx, id, "")
		return err
	}
	s.owned.mu.Unlock()
}
