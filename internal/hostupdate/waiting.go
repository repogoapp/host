package hostupdate

import (
	"context"
	"time"
)

// A host inside the desktop app is replaced on disk by the app's updater while
// it runs. It goes on serving from memory and restarts into the new one once
// nothing is running, or as soon as someone agrees to stop what is.

// Waiting is a host whose replacement is in place, and the work it waits on.
type Waiting struct {
	To   string `json:"to"`
	Busy Busy   `json:"busy"`
	// Live is work with nothing to count: a voice assistant, a recording.
	Live bool `json:"live,omitempty"`
}

// agreeFor is how long an agreement to stop work holds: the app still has to
// download the release (about 150 MB) after a phone agreed to it.
const agreeFor = 10 * time.Minute

// waitForIdle is how often a replaced host looks again for work to end. A var for tests.
var waitForIdle = time.Second

func (u *Updater) busy() Busy {
	return Busy{Chats: u.d.Turns.ActiveChats(), Terminals: u.d.Terminals(), Actions: u.d.Actions()}
}

func (u *Updater) live() bool { return u.d.Live != nil && u.d.Live() }

// Waiting is the restart this host still owes, nil when it owes none.
func (u *Updater) Waiting() *Waiting {
	to := u.replacedBy()
	if to == "" {
		return nil
	}
	return &Waiting{To: to, Busy: u.busy(), Live: u.live()}
}

func (u *Updater) replacedBy() string {
	u.wait.Lock()
	defer u.wait.Unlock()
	return u.replaced
}

// agree lets the restart cut work off, now or once the app is replaced.
func (u *Updater) agree() {
	u.wait.Lock()
	u.agreedUntil = time.Now().Add(agreeFor)
	u.wait.Unlock()
	select {
	case u.wake <- struct{}{}:
	default:
	}
}

func (u *Updater) agreed() bool {
	u.wait.Lock()
	defer u.wait.Unlock()
	return time.Now().Before(u.agreedUntil)
}

// Replaced restarts into version to, which now stands where this host started from.
func (u *Updater) Replaced(ctx context.Context, to string) {
	u.wait.Lock()
	u.replaced = to
	u.wait.Unlock()
	u.RestartWhenIdle(ctx, func() {})
}

// RestartWhenIdle restarts once nothing is running, with new turns held off,
// or at once when someone agrees to stop what is. before runs just ahead of it.
func (u *Updater) RestartWhenIdle(ctx context.Context, before func()) {
	for !u.agreed() && !u.idle() {
		select {
		case <-ctx.Done():
			return
		case <-u.wake:
		case <-time.After(waitForIdle):
		}
	}
	// The reply that agreed reaches its caller before the host goes away.
	select {
	case <-ctx.Done():
	case <-time.After(restartDelay):
		before()
		u.d.Restart()
	}
}

// idle is whether nothing would be cut off, closing admission when so.
func (u *Updater) idle() bool {
	if u.busy().any() || u.live() {
		return false
	}
	return u.d.Turns.GuardUpdate(true, false) == nil
}
