package assistants

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/permissions"
	"github.com/repogoapp/host/internal/syscmd"
)

// skydive drives OpenAI's Skydive, which has no public control: a reopen
// event (a Dock click) starts a voice session, and its Session menu, through
// Accessibility, gives the state and the stop. ChatGPT launches it with its
// sign-in, so a quit Skydive starts only from ChatGPT: its Open Skydive
// button, pressed through Accessibility.
type skydive struct{}

const (
	skydiveBundleID = "com.openai.sky.dive"
	skydiveMenu     = "Session"
	chatGPTBundleID = "com.openai.codex"
	chatGPTOpen     = "Open Skydive"
)

// The Session menu's items, by title: Skydive gives them no other names.
const (
	itemShowComposer = "Show Composer"
	itemHideComposer = "Hide Composer"
	itemStopAndHide  = "Stop Skydive and Hide Composer"
	itemStopVoice    = "Stop Voice"
	itemStop         = "Stop Skydive"
)

// skydiveApps is what driving Skydive takes control of: Skydive, and
// ChatGPT, which opens it.
var skydiveApps = []string{skydiveBundleID, chatGPTBundleID}

var (
	errNoChatGPT     = errkind.New(errkind.Unavailable, "ChatGPT isn't installed on the Mac; Skydive opens from it")
	errNoOpenSkydive = errkind.New(errkind.Unavailable, "ChatGPT shows no Open Skydive button; open Skydive from ChatGPT on the Mac")
	errSkydiveMenu   = errkind.New(errkind.Unavailable, "Skydive's Session menu has changed; RepoGo can't read it")
)

func (skydive) company() string { return "openai" }
func (skydive) id() string      { return "skydive" }
func (skydive) name() string    { return "Skydive" }

func (skydive) status(context.Context) (State, error) {
	if _, err := os.Stat(skydiveApp()); errors.Is(err, os.ErrNotExist) {
		return NotInstalled, nil
	} else if err != nil {
		return "", err
	}
	// Before the running check, so a phone hears it before a start brings
	// ChatGPT to the front only to fail.
	if !permissions.MayControl(skydiveApps, false) {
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
	if err == nil && !st.Active() {
		skydiveAnswers.reset()
	}
	return st, err
}

// needsAccess is whether Skydive is installed and the host may not control
// it and ChatGPT.
func (d skydive) needsAccess() bool {
	return d.controls() != nil && !permissions.MayControl(skydiveApps, false)
}

// controls is Skydive and ChatGPT once Skydive is installed, else none.
func (skydive) controls() []string {
	if _, err := os.Stat(skydiveApp()); err != nil {
		return nil
	}
	return skydiveApps
}

// readsScreen: Skydive's replies are read off a capture of its overlay.
func (skydive) readsScreen() {}

// start starts a voice session, launching Skydive through ChatGPT first
// when it isn't running.
func (d skydive) start(ctx context.Context) error {
	pid, err := skydivePID()
	if err != nil {
		return err
	}
	if pid == 0 {
		if err := openFromChatGPT(ctx); err != nil {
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
	_, err = syscmd.Output(ctx, 5*time.Second, "open", "-g", "-b", skydiveBundleID)
	return err
}

// openFromChatGPT launches Skydive the one way there is: ChatGPT's Open
// Skydive button. ChatGPT comes to the front first, opened if need be, as
// only a window on screen shows its buttons.
func openFromChatGPT(ctx context.Context) error {
	if _, err := syscmd.Output(ctx, 10*time.Second, "open", "-b", chatGPTBundleID); err != nil {
		return errNoChatGPT
	}
	// A launching ChatGPT takes a few seconds to show its window.
	find, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	err := poll(find, func() (bool, error) {
		pid, err := appPID("ChatGPT")
		if err != nil || pid == 0 {
			return false, err
		}
		if err := pressAppButton(pid, chatGPTOpen); !errors.Is(err, errNoButton) {
			return err == nil, err
		}
		return false, nil
	})
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		return errNoOpenSkydive
	}
	return err
}

// Skydive's launcher shows its text on its voice buttons: the pill's, a
// status word, then the title of each step it takes, latest last. Its answers
// are drawn in its overlay, read in the background (`skydiveAnswers`). What
// you type is in its Instructions box; spoken words aren't shown anywhere.
const (
	skydiveLauncher     = "Skydive Launcher"
	skydiveVoice        = "Expand voice input"
	skydiveInstructions = "Instructions"
)

// lines is Skydive's latest step, its latest answer as last read, and what's
// typed in its Instructions box.
func (skydive) lines(context.Context) lines {
	pid, err := skydivePID()
	if err != nil || pid == 0 {
		return lines{}
	}
	var l lines
	values, _ := appValues(pid, skydiveLauncher, skydiveVoice)
	for _, v := range values {
		if v = strings.TrimSpace(v); !skydiveStatus(v) {
			l.action = v
		}
	}
	typed, _ := appValues(pid, skydiveLauncher, skydiveInstructions)
	for _, v := range typed {
		if v = strings.TrimSpace(v); v != "" {
			l.heard = v
		}
	}
	l.message = skydiveAnswers.latest(pid)
	return l
}

// skydiveStatus is a word Skydive shows on its pill while it isn't on a step:
// its states, and what it says while one starts ("Connecting…").
func skydiveStatus(text string) bool {
	switch text {
	case "", "Listening", "Working", "Talk or type", "Starting voice…":
		return true
	}
	word := strings.TrimRight(text, "…. ")
	return word != text && !strings.Contains(word, " ")
}

// readable drops the lines text recognition found that are only a mark (a
// bullet, a dot by the bubble), keeping the rest in order.
func readable(text string) string {
	var lines []string
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); strings.ContainsFunc(line, unicode.IsLetter) || strings.ContainsFunc(line, unicode.IsDigit) {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// skydiveAnswers reads Skydive's overlay at most every answerEvery, off the
// caller's path: the first read loads Vision's model, which takes most of a
// minute, and the watcher mustn't wait on it.
var skydiveAnswers answers

const answerEvery = 1500 * time.Millisecond

type answers struct {
	mu      sync.Mutex
	text    string
	at      time.Time
	reading bool
}

// latest is the last read's text, starting a new read when it's due.
func (a *answers) latest(pid int) string {
	// The overlay is read off a capture: without Screen Recording each try
	// would only raise macOS's dialog again, so the reply place says how.
	if !permissions.MayRecordScreen() {
		return permissions.ScreenRecording("show Skydive's replies on your phone")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.reading && time.Since(a.at) >= answerEvery {
		a.reading = true
		go func() {
			text, err := readOverlay(context.Background(), pid)
			a.mu.Lock()
			defer a.mu.Unlock()
			a.reading, a.at = false, time.Now()
			if err == nil {
				a.text = readable(text)
			}
		}()
	}
	return a.text
}

// reset forgets the last session's answer.
func (a *answers) reset() {
	a.mu.Lock()
	a.text = ""
	a.mu.Unlock()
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
