package screens

import (
	"bufio"
	"context"
	"os/exec"
	"regexp"
	"runtime"
	"time"

	"github.com/repogoapp/host/internal/proctree"
	"github.com/repogoapp/host/internal/randhex"
	"github.com/repogoapp/host/internal/screens/emulator"
)

// frontSettles is how long a simulator must show no app before it counts as
// its Home Screen: switching apps shows none for a moment.
const frontSettles = 400 * time.Millisecond

// frontEnds is how long a cancelled follower has to end before its output is closed.
const frontEnds = 2 * time.Second

const (
	// iosFront picks out what SpringBoard logs as the app in front changes.
	iosFront     = `subsystem == "com.apple.SpringBoard" AND category == "Common" AND eventMessage BEGINSWITH "Front display did change"`
	androidFront = `logcat -b events -v epoch -T 1 wm_set_resumed_activity:I "*:S"`
	androidNow   = `dumpsys activity activities | grep -E -m1 'topResumedActivity|mResumedActivity'`
)

var (
	iosFrontApp     = regexp.MustCompile(`Front display did change: (?:\(null\)|<SBApplication: \w+; ([\w.-]+)>)`)
	androidFrontApp = regexp.MustCompile(`wm_set_resumed_activity: \[\d+,([\w.]+)/`)
	androidNowApp   = regexp.MustCompile(` ([\w.]+)/`)
)

// Front tells changed which app is in front on a running simulator or
// emulator, "" for an iPhone's Home Screen: what's there now, then each
// change, one call at a time. It returns once the screen shuts down or ctx ends.
func (m *Manager) Front(ctx context.Context, id string, changed func(app string)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var cmd *exec.Cmd
	var line *regexp.Regexp
	now := make(chan string, 1)
	if udid.MatchString(id) {
		// The simulator's own log process outlives the simctl that started it,
		// so both are found by a mark in the predicate and ended together.
		mark := randhex.New(8)
		cmd = exec.CommandContext(ctx, "xcrun", "simctl", "spawn", id, "log", "stream", "--style", "compact", "--predicate",
			iosFront+` AND eventMessage != "`+mark+`"`)
		cmd.Cancel = func() error { return exec.Command("pkill", "-f", mark).Run() }
		line = iosFrontApp
		go func() { now <- m.frontNow(ctx, id) }()
	} else {
		adb, serial := androidTool("platform-tools", "adb"), runningAVDs(ctx)[id]
		if serial == "" {
			return ErrNotRunning
		}
		cmd = exec.CommandContext(ctx, adb, "-s", serial, "shell", androidFront)
		proctree.Own(cmd)
		proctree.KillOnCancel(cmd)
		line = androidFrontApp
		go func() {
			out, _ := run(ctx, adb, "-s", serial, "shell", androidNow)
			now <- group(androidNowApp, string(out))
		}()
	}
	cmd.WaitDelay = frontEnds
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	seen := make(chan string)
	go func() {
		defer close(seen)
		for lines := bufio.NewScanner(out); lines.Scan(); {
			if app := line.FindStringSubmatch(lines.Text()); app != nil {
				select {
				case seen <- app[1]:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
	home := stoppedTimer()
	defer home.Stop()
	for {
		select {
		case app := <-now:
			now = nil
			if app != "" {
				changed(app)
			}
		case app, ok := <-seen:
			if !ok {
				return cmd.Wait()
			}
			now = nil // older than this
			if app == "" {
				home.Reset(frontSettles)
				continue
			}
			home.Stop()
			changed(app)
		case <-home.C:
			changed("")
		}
	}
}

// frontNow is the app in front on a simulator, "" when it can't be read.
func (m *Manager) frontNow(ctx context.Context, id string) string {
	c, unlock, err := m.lockAgent(ctx, id)
	if err != nil {
		return ""
	}
	defer unlock()
	read, err := c.readIOSElements(ctx)
	if err != nil {
		return ""
	}
	return simulators.bundle(ctx, runningApp(read.pid)).id
}

// Viewed is the iOS simulators someone has open in RepoGo.
func (m *Manager) Viewed() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for id, c := range m.controllers {
		if c.d.Platform == PlatformIOS && c.d.Kind != KindDisplay && c.streaming() {
			out = append(out, id)
		}
	}
	return out
}

// RunningEmulators is the AVDs with an emulator running, by its files alone.
func RunningEmulators() []string {
	if runtime.GOOS == "windows" {
		return nil
	}
	return emulator.AVDs()
}

func group(re *regexp.Regexp, s string) string {
	if m := re.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}
