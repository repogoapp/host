package assistants

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/syscmd"
)

// skydive drives OpenAI's Skydive, which has no public control: a reopen
// event (a Dock click) starts a voice session, and its Session menu, through
// Accessibility, gives the state and the stop. ChatGPT launches it with its
// sign-in, so a quit Skydive starts only from ChatGPT.
type skydive struct{}

const (
	skydiveBundleID = "com.openai.sky.dive"
	skydiveMenu     = "Session"
)

// The Session menu's items, by title: Skydive gives them no other names.
const (
	itemShowComposer = "Show Composer"
	itemHideComposer = "Hide Composer"
	itemStopAndHide  = "Stop Skydive and Hide Composer"
	itemStartVoice   = "Start Voice"
	itemStopVoice    = "Stop Voice"
	itemStop         = "Stop Skydive"
)

var (
	errSkydiveNotRunning = errkind.New(errkind.Unavailable, "Skydive isn't running; open it from ChatGPT on the Mac")
	errSkydiveMenu       = errkind.New(errkind.Unavailable, "Skydive's Session menu has changed; RepoGo can't read it")
)

func (skydive) id() string   { return "skydive" }
func (skydive) name() string { return "Skydive" }

func (skydive) status(ctx context.Context) (State, error) {
	if _, err := os.Stat(skydiveApp()); errors.Is(err, os.ErrNotExist) {
		return NotInstalled, nil
	} else if err != nil {
		return "", err
	}
	pid, err := skydivePID()
	if err != nil || pid == 0 {
		return NotRunning, err
	}
	m, err := readAppMenu(pid, skydiveMenu)
	if err != nil {
		return "", err
	}
	return skydiveState(m)
}

func (skydive) start(ctx context.Context) error {
	pid, err := skydivePID()
	if err != nil {
		return err
	}
	if pid == 0 {
		return errSkydiveNotRunning
	}
	_, err = syscmd.Output(ctx, 5*time.Second, "open", "-g", "-b", skydiveBundleID)
	return err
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

// mute presses Stop Voice, which keeps the session, or Start Voice.
func (skydive) mute(ctx context.Context, muted bool) error {
	pid, err := skydivePID()
	if err != nil {
		return err
	}
	if pid == 0 {
		return errSkydiveNotRunning
	}
	item := itemStartVoice
	if muted {
		item = itemStopVoice
	}
	return pressAppMenu(pid, skydiveMenu, item)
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
