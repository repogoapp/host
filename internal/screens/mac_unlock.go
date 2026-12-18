package screens

import (
	"context"
	"strings"
	"time"
	"unicode"

	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/screens/capture"
	"github.com/repogoapp/host/internal/screens/desktop"
)

const (
	loginWait   = 6 * time.Second
	loginPoll   = 100 * time.Millisecond
	keysymShift = 0xffe1
)

var (
	errUnlockBusy  = errkind.New(errkind.Unavailable, "Your Mac is unlocking. Try again in a moment.")
	errUnlockInput = errkind.New(errkind.Unavailable, "The Mac didn’t unlock. Try again.")
)

// DesktopUnlock pins the attempt to the caller's authenticated Screen Sharing
// connection. Neither a reconnect nor another viewer can take it over.
func (m *Manager) DesktopUnlock(ctx context.Context, phone, id, password string) (string, error) {
	if id != DisplayID {
		return "", errkind.New(errkind.Invalid, "Choose the Mac’s display.")
	}
	if password == "" || len(password) > 1024 || strings.IndexFunc(password, unicode.IsControl) >= 0 {
		return "", errkind.New(errkind.Invalid, "Enter a valid Mac login password.")
	}
	m.mu.Lock()
	c := m.controllers[id]
	m.mu.Unlock()
	if c == nil || c.d.Kind != KindDisplay || c.d.Platform != PlatformMacOS || phone == "" {
		return "", ErrNotStreaming
	}
	c.mu.Lock()
	var view *liveView
	for _, v := range c.views {
		if v.phone == phone {
			view = v
		}
	}
	c.mu.Unlock()
	if view == nil {
		return "", ErrNotStreaming
	}
	defer c.refreshDesktop()
	return m.unlockMac(ctx, view.done, loginActions{
		locked: desktop.Locked, ready: desktop.LoginReady, wake: desktop.WakeLogin,
		shift: func() error { return chord(view.forward, keysymShift) },
		submit: func() (bool, error) {
			// A stalled input pipe mustn't replay a password on a later lock screen.
			until := time.Now().Add(2 * time.Second)
			send, cancel := context.WithDeadline(ctx, until)
			defer cancel()
			data, err := c.commandVia(send, view.forward, capture.Input{
				Action: capture.ActionUnlock, Value: password, UnlockUntilMS: until.UnixMilli(),
			})
			return string(data) == "true", err
		},
	})
}

type loginActions struct {
	locked, ready func() bool
	wake          func() func()
	shift         func() error
	submit        func() (bool, error)
}

func (m *Manager) unlockMac(ctx context.Context, closed <-chan struct{}, login loginActions) (string, error) {
	if !m.unlockMu.TryLock() {
		return "", errUnlockBusy
	}
	defer m.unlockMu.Unlock()
	if !login.locked() {
		return "already_unlocked", nil
	}
	release := login.wake()
	defer release()
	tick := time.NewTicker(loginPoll)
	defer tick.Stop()
	start := time.Now()
	shifted, submitted, fieldLeft := false, false, false
	var readySince time.Time
	for {
		if !login.locked() {
			return "unlocked", nil
		}
		ready := login.ready()
		select {
		case <-closed:
			return "", ErrNotStreaming
		case <-ctx.Done():
			return "", ctx.Err()
		default:
		}
		elapsed := time.Since(start)
		switch {
		case submitted:
			// A field that never lost focus can still be authenticating.
			// Only a stable return to it is evidence of an early rejection.
			if !ready {
				fieldLeft = true
				readySince = time.Time{}
			} else if fieldLeft && readySince.IsZero() {
				readySince = time.Now()
			}
			returned := !readySince.IsZero() && time.Since(readySince) >= time.Second
			if ready && (returned || elapsed >= loginWait) {
				return "wrong_password", nil
			}
			if elapsed >= loginWait {
				return "timed_out", nil
			}
		case elapsed >= loginWait:
			return "not_ready", nil
		case ready:
			// Allow the wake animation to settle even if secure input was
			// active before the display came on.
			if readySince.IsZero() {
				readySince = time.Now()
			}
			if time.Since(readySince) >= 500*time.Millisecond {
				sent, err := login.submit()
				if err != nil {
					return "", errUnlockInput
				}
				if !sent {
					if !login.locked() {
						return "unlocked", nil
					}
					return "not_ready", nil
				}
				submitted = true
				readySince = time.Time{}
				start = time.Now()
			}
		default:
			readySince = time.Time{}
			if !shifted && elapsed >= 750*time.Millisecond {
				if login.shift() != nil {
					return "", errUnlockInput
				}
				shifted = true
			}
		}
		select {
		case <-closed:
			return "", ErrNotStreaming
		case <-ctx.Done():
			return "", ctx.Err()
		case <-tick.C:
		}
	}
}
