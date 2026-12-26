package assistants

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/permissions"
	"github.com/repogoapp/host/internal/syscmd"
)

// skydive drives OpenAI's Skydive, which has no public control: a reopen
// event (a Dock click) starts a voice session, and its Session menu, through
// Accessibility, gives the state and the stop. It opens and keeps its sign-in
// without ChatGPT running.
type skydive struct{}

const (
	skydiveBundleID = "com.openai.sky.dive"
	skydiveMenu     = "Session"
)

// voiceGrace is how long an open pill may take to start its own voice.
const voiceGrace = time.Second

// endGrace is how long a session may take to end by itself with its voice off.
const endGrace = time.Second

// expandGrace is how long the pill may take to expand.
const expandGrace = time.Second

// The Session menu's items, by title: Skydive gives them no other names.
const (
	itemShowComposer = "Show Composer"
	itemHideComposer = "Hide Composer"
	itemStopAndHide  = "Stop Skydive and Hide Composer"
	itemStartVoice   = "Start Voice"
	itemStopVoice    = "Stop Voice"
	itemStop         = "Stop Skydive"
)

// skydiveApps is what driving Skydive takes control of.
var skydiveApps = []string{skydiveBundleID}

var errSkydiveMenu = errkind.New(errkind.Unavailable, "Skydive's Session menu has changed; RepoGo can't read it")

func (skydive) company() string { return "openai" }
func (skydive) id() string      { return "skydive" }
func (skydive) name() string    { return "Skydive" }

func (skydive) status(context.Context) (State, error) {
	if _, err := os.Stat(skydiveApp()); errors.Is(err, os.ErrNotExist) {
		return NotInstalled, nil
	} else if err != nil {
		return "", err
	}
	// Before the running check, so a phone hears it before a start opens
	// Skydive only to fail.
	if !permissions.Held(skydiveApps) {
		return "", errNotTrusted()
	}
	pid, err := skydivePID()
	if err != nil || pid == 0 {
		return NotRunning, err
	}
	m, err := readAppMenu(pid, skydiveMenu)
	if err != nil {
		return "", err
	}
	st, err := skydiveState(m)
	// Its own mic button mutes a session whose voice the menu still has on.
	if st == Listening && launcherMuted(readLauncher(pid)) {
		st = Muted
	}
	return st, err
}

// needsAccess is whether Skydive is installed and the host may not control
// it.
func (d skydive) needsAccess() bool {
	return d.controls() != nil && !permissions.Held(skydiveApps)
}

// controls is Skydive once it's installed, else none.
func (skydive) controls() []string {
	if _, err := os.Stat(skydiveApp()); err != nil {
		return nil
	}
	return skydiveApps
}

// start starts a voice session, launching Skydive first when it isn't
// running.
func (d skydive) start(ctx context.Context) error {
	pid, err := skydivePID()
	if err != nil {
		return err
	}
	if pid == 0 {
		if err := openSkydive(ctx); err != nil {
			return err
		}
		// Up once its menu reads: a reopen before then is lost.
		var st State
		if err := poll(ctx, func() (bool, error) {
			st, err = d.status(ctx)
			return err == nil && st != NotRunning, nil
		}); err != nil {
			return err
		}
		if st.Active() {
			return nil
		}
	}
	if st, err := d.status(ctx); err != nil {
		return err
	} else if st != Open {
		if err := openSkydive(ctx); err != nil {
			return err
		}
	}
	return voiceOn(ctx, d.status, func() error { return d.listen(ctx, true) })
}

// openSkydive launches Skydive, or reopens it when it's running, without
// taking the front.
func openSkydive(ctx context.Context) error {
	_, err := syscmd.Output(ctx, 5*time.Second, "open", "-g", "-b", skydiveBundleID)
	return err
}

// voiceOn waits for the session, pressing Start Voice when only the pill
// comes up: closed with its voice off, Skydive opens with it off again. An
// open pill gets a moment first, as one on its way to a session shows it too,
// and another press if the first came too early.
func voiceOn(ctx context.Context, status func(context.Context) (State, error), press func() error) error {
	var openSince time.Time
	return poll(ctx, func() (bool, error) {
		st, err := status(ctx)
		if err != nil || st.Active() {
			return err == nil, err
		}
		switch {
		case st != Open:
			openSince = time.Time{}
		case openSince.IsZero():
			openSince = time.Now()
		case time.Since(openSince) >= voiceGrace:
			openSince = time.Now()
			// Its item is gone when the session began since the read, which
			// the next one sees.
			if err := press(); errors.Is(err, errkind.ErrDenied) {
				return false, err
			}
		}
		return false, nil
	})
}

// Skydive's launcher shows its text on its voice buttons: the pill's, a
// status word, then the title of each step it takes, latest last. What you
// type is in its Instructions box. Its spoken answers are drawn only in an
// overlay, readable only off a screen capture, so the phone shows its latest
// step instead and Screen Recording isn't needed.
const (
	skydiveLauncher     = "Skydive Launcher"
	skydiveVoice        = "Expand voice input"
	skydiveInstructions = "Instructions"
	// The mic button, by what a press does.
	skydiveMute   = "Mute microphone"
	skydiveUnmute = "Unmute microphone"
	// The mic button with the voice off.
	skydiveSpeak = "Speak to Skydive"
	// The pill's text while muted.
	skydiveMutedText = "Microphone muted"
	// The line under the launcher while Skydive holds its voice at a usage
	// limit, and the button beside it that goes on.
	skydiveUsage    = "Usage"
	skydiveContinue = "Continue"
)

// readLauncher is what the launcher shows; nothing when it can't be read.
func readLauncher(pid int) window {
	w, _ := readAppWindow(pid, skydiveLauncher)
	return w
}

// launcherPause is the usage line Skydive shows while it waits for Continue
// ("Paused · 24% of weekly limit left"), and whether it is waiting. Both the
// line and the button must show: another message may have a Continue too.
func launcherPause(w window) (message string, paused bool) {
	usage := w.values(skydiveUsage)
	if len(usage) == 0 || !w.button(skydiveContinue) {
		return "", false
	}
	return usage[0], true
}

// usagePaused reads whether Skydive holds its voice at a usage limit, and what
// it says about it. A launcher that can't be read is not paused.
func (skydive) usagePaused(context.Context) (message string, paused bool) {
	pid, err := skydivePID()
	if err != nil || pid == 0 {
		return "", false
	}
	return launcherPause(readLauncher(pid))
}

// continueUsage presses Continue on Skydive's usage line, which turns its voice
// back on. It presses only while the line still shows, so a stale yes does nothing.
func (skydive) continueUsage(context.Context) error {
	pid, err := skydivePID()
	if err != nil {
		return err
	}
	if pid == 0 {
		return errNoSession
	}
	if _, paused := launcherPause(readLauncher(pid)); !paused {
		return errNotPaused
	}
	return pressAppButton(pid, skydiveContinue)
}

// launcherMuted is whether the session is muted, by the mic button or, shrunk
// to the pill, by its text.
func launcherMuted(w window) bool {
	return w.button(skydiveUnmute) || slices.Contains(w.values(skydiveVoice), skydiveMutedText)
}

// launcherBusy is whether Skydive says it's at work: a step's title, or
// Working, on whichever voice button shows.
func launcherBusy(w window) bool {
	return slices.ContainsFunc(w.values(skydiveVoice, skydiveMute, skydiveUnmute, skydiveSpeak), func(text string) bool {
		return strings.HasPrefix(text, "Working") || !skydiveStatus(text)
	})
}

// launcherLines is Skydive's latest step and what's typed in its Instructions box.
func launcherLines(w window) lines {
	var l lines
	for _, v := range w.values(skydiveVoice) {
		if !skydiveStatus(v) {
			l.action = v
		}
	}
	for _, v := range w.values(skydiveInstructions) {
		l.heard = cmp.Or(v, l.heard)
	}
	return l
}

func (skydive) lines(context.Context) lines {
	pid, err := skydivePID()
	if err != nil || pid == 0 {
		return lines{}
	}
	return launcherLines(readLauncher(pid))
}

// skydiveStatus is a word Skydive shows on its pill while it isn't on a step:
// its states, and what it says while one starts ("Connecting…").
func skydiveStatus(text string) bool {
	switch text {
	case "", "Listening", "Working", "Talk or type", "Starting voice…", skydiveMutedText:
		return true
	}
	word := strings.TrimRight(text, "…. ")
	return word != text && !strings.Contains(word, " ")
}

// listen presses the launcher's mic button, which keeps the voice connected,
// so it's back at once. Without that button it's the Session menu's Start
// Voice or Stop Voice. Closed shows Start Voice too, so the service asks only
// during a session.
func (skydive) listen(ctx context.Context, on bool) error {
	pid, err := skydivePID()
	if err != nil {
		return err
	}
	if pid == 0 {
		return errNoSession
	}
	button := skydiveMute
	if on {
		button = skydiveUnmute
	}
	switch {
	case showsMic(ctx, pid, button):
		return pressAppButton(pid, button)
	case on:
		return pressAppMenu(pid, skydiveMenu, itemStartVoice)
	}
	return stopVoice(pid)
}

// showsMic is whether the launcher has that mic button to press. Its pill has
// none, so one with its voice connected is expanded first.
func showsMic(ctx context.Context, pid int, button string) bool {
	if readLauncher(pid).button(button) {
		return true
	}
	if m, err := readAppMenu(pid, skydiveMenu); err != nil || !m.has(itemStopVoice) {
		return false
	}
	if pressAppButton(pid, skydiveVoice) != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, expandGrace)
	defer cancel()
	return poll(ctx, func() (bool, error) { return readLauncher(pid).button(button), nil }) == nil
}

// stopVoice presses the Session menu's Stop Voice, if it's there: the
// session goes on, its voice no longer connected.
func stopVoice(pid int) error {
	m, err := readAppMenu(pid, skydiveMenu)
	if err != nil || !m.has(itemStopVoice) {
		return err
	}
	return pressAppMenu(pid, skydiveMenu, itemStopVoice)
}

// leave turns the voice off, then ends the session it leaves behind, whose
// Stop button stays; one at work on something goes on with it.
func (skydive) leave(ctx context.Context) error {
	pid, err := skydivePID()
	if err != nil || pid == 0 {
		return err
	}
	// Before the press too, as the text may change with it.
	busy := launcherBusy(readLauncher(pid))
	if err := stopVoice(pid); err != nil {
		return err
	}
	// It often ends by itself.
	wait, cancel := context.WithTimeout(ctx, endGrace)
	defer cancel()
	if poll(wait, func() (bool, error) {
		m, err := readAppMenu(pid, skydiveMenu)
		return err == nil && !m[itemStop], nil
	}) == nil || ctx.Err() != nil || busy || launcherBusy(readLauncher(pid)) {
		return ctx.Err()
	}
	return pressAppMenu(pid, skydiveMenu, itemStop)
}

// stop ends the session and hides the composer, so Skydive is back to
// closed: in one press while the composer shows, else Stop then Hide.
func (skydive) stop(ctx context.Context) error {
	pid, err := skydivePID()
	if err != nil || pid == 0 {
		return err
	}
	for _, item := range []string{itemStopAndHide, itemStop, itemHideComposer} {
		m, err := readAppMenu(pid, skydiveMenu)
		if err != nil {
			return err
		}
		if !m[item] {
			continue
		}
		if err := pressAppMenu(pid, skydiveMenu, item); err != nil {
			return err
		}
		if err := poll(ctx, func() (bool, error) {
			m, err := readAppMenu(pid, skydiveMenu)
			return err == nil && !m[item], err
		}); err != nil {
			return err
		}
	}
	return nil
}

// skydiveState reads the Session menu, whose items change with the state.
// Closed needs its own item too, so a renamed menu errors rather than
// reading as closed.
func skydiveState(m menu) (State, error) {
	switch {
	case m.has(itemStopVoice):
		return Listening, nil
	case m[itemStop]:
		return Muted, nil
	case m.has(itemHideComposer) || m.has(itemStopAndHide):
		return Open, nil
	case m.has(itemShowComposer):
		return Closed, nil
	}
	return "", errSkydiveMenu
}

func skydiveApp() string {
	return filepath.Join(agent.ConfigHome("CODEX_HOME", ".codex"), "skydive", "Skydive.app")
}

// skydivePID is 0 when Skydive isn't running. The exact name keeps
// SkydiveHelper out.
func skydivePID() (int, error) { return appPID("Skydive") }
