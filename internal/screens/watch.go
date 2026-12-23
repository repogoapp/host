package screens

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/projectwatch"
	"github.com/repogoapp/host/internal/screens/emulator"
)

func init() { emit.Register(Changed{}) }

// Changed tells every device this machine's screens moved: one was added,
// removed, booted or shut down, or its display came or went. Each asks
// screens.list again.
type Changed struct{}

func (Changed) Method() string { return "screens.changed" }

const (
	// settleFor is how long the files must be quiet: a boot writes several times.
	settleFor = 500 * time.Millisecond
	// settleAtMost is how long changes that never go quiet can hold the event.
	settleAtMost = 2 * time.Second
	// sharingGoneFor is how long Screen Sharing must stay off to count:
	// switching to Remote Management turns it off for up to 6 s.
	sharingGoneFor = 10 * time.Second
	// followEvery is how often a starting or stopping emulator is looked at.
	followEvery = 2 * time.Second
	// rearmEvery is how often folders made since (a first simulator or
	// emulator) are looked for.
	rearmEvery = time.Minute
)

// move is what a changed file says about the screens.
type move int

const (
	moveNone move = iota
	// moveList is a device added, removed, booted or shut down.
	moveList
	// moveEmulator is an emulator's process starting or leaving; adb agrees later.
	moveEmulator
	// moveSharing is one of launchd's switches, maybe Screen Sharing's.
	moveSharing
)

// places are the folders and files that say which screens there are.
type places struct {
	simulators string
	avds       string
	running    []string
	sharing    string
}

func watchedPlaces() places {
	home, _ := os.UserHomeDir()
	p := places{avds: resolved(avdHome()), sharing: sharingSetting}
	if sharingSetting != "" {
		p.simulators = resolved(filepath.Join(home, "Library/Developer/CoreSimulator/Devices"))
	}
	for _, dir := range emulator.RunningDirs() {
		p.running = append(p.running, resolved(dir))
	}
	return p
}

// resolved is path as the system's change events name it.
func resolved(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return path
}

// existing are the folders to watch that are there now.
func (p places) existing() []string {
	dirs := append([]string{p.simulators, p.avds}, p.running...)
	if p.sharing != "" {
		dirs = append(dirs, filepath.Dir(p.sharing))
	}
	return slices.DeleteFunc(dirs, func(dir string) bool {
		info, err := os.Stat(dir)
		return dir == "" || err != nil || !info.IsDir()
	})
}

var udid = regexp.MustCompile(`^[0-9A-F]{8}(-[0-9A-F]{4}){3}-[0-9A-F]{12}$`)

// moved says what path changing means. A running simulator writes inside its
// folder all the time, so only the files that hold a device's state count.
func (p places) moved(path string) move {
	dir, name := filepath.Dir(path), filepath.Base(path)
	switch {
	case p.sharing != "" && path == p.sharing:
		return moveSharing
	case p.simulators != "" && dir == p.simulators && (name == "device_set.plist" || udid.MatchString(name)),
		p.simulators != "" && filepath.Dir(dir) == p.simulators && name == "device.plist",
		dir == p.avds && (strings.HasSuffix(name, ".ini") || strings.HasSuffix(name, ".avd")):
		return moveList
	case slices.Contains(p.running, dir) && strings.HasPrefix(name, "pid_") && strings.HasSuffix(name, ".ini"):
		return moveEmulator
	}
	return moveNone
}

// Watch sends Changed whenever this machine's screens move, whoever moved
// them: a device, Xcode, Android Studio or System Settings. Until ctx ends.
func (m *Manager) Watch(ctx context.Context) {
	moves := map[move]chan struct{}{
		moveList: make(chan struct{}, 1), moveEmulator: make(chan struct{}, 1), moveSharing: make(chan struct{}, 1),
	}
	var stop func()
	var watching []string
	arm := func() (rearmed bool) {
		p := watchedPlaces()
		dirs := p.existing()
		if slices.Equal(dirs, watching) {
			return false
		}
		if stop != nil {
			stop()
			stop = nil
		}
		watching = dirs
		if len(dirs) == 0 {
			return true
		}
		var ok bool
		stop, ok = projectwatch.Tree(dirs, func(path string) {
			if mv := p.moved(path); mv != moveNone {
				poke(moves[mv])
			}
		}, func() { poke(moves[moveList]) })
		if !ok {
			stop = nil
			m.log.Warn("screens: can't watch for changes", "dirs", dirs)
		}
		return true
	}
	arm()
	defer func() {
		if stop != nil {
			stop()
		}
	}()

	sharing := sharingNow(ctx)
	settle, follow, check := stoppedTimer(), stoppedTimer(), stoppedTimer()
	defer settle.Stop()
	defer follow.Stop()
	defer check.Stop()
	rearm := time.NewTicker(rearmEvery)
	defer rearm.Stop()
	var followUntil, sharingGone, unsaid time.Time
	// moved sends the event once things are quiet.
	moved := func() {
		if unsaid.IsZero() {
			unsaid = time.Now()
		}
		settle.Reset(max(0, min(settleFor, settleAtMost-time.Since(unsaid))))
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-moves[moveList]:
			moved()
		case <-transitions.moved:
			moved()
		case <-moves[moveEmulator]:
			moved()
			followUntil = time.Now().Add(bootWait)
			follow.Reset(followEvery)
		case <-follow.C:
			if emulatorsSettled(ctx) {
				moved()
			} else if time.Now().Before(followUntil) {
				follow.Reset(followEvery)
			}
		case <-moves[moveSharing]:
			check.Reset(settleFor)
		case <-check.C:
			switch on := sharingNow(ctx); {
			case on == sharing:
				sharingGone = time.Time{}
			case !on && sharingGone.IsZero():
				sharingGone = time.Now()
				check.Reset(sharingGoneFor)
			case !on && time.Since(sharingGone) < sharingGoneFor:
				check.Reset(sharingGoneFor - time.Since(sharingGone))
			default:
				sharing, sharingGone = on, time.Time{}
				moved()
			}
		case <-rearm.C:
			if arm() {
				moved()
			}
		case <-settle.C:
			unsaid = time.Time{}
			m.log.Debug("screens: changed")
			m.events.All(Changed{})
		}
	}
}

// emulatorsSettled is whether adb, which screens.list reads, agrees with the
// emulators' own files: it hears of one seconds after its process starts.
func emulatorsSettled(ctx context.Context) bool {
	screens, err := ListAndroid(ctx)
	return err == nil && !slices.ContainsFunc(screens, func(s Screen) bool {
		return s.Booted() != emulator.Running(s.ID)
	})
}

// poke wakes a loop without waiting for it; one wake covers many.
func poke(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}

func stoppedTimer() *time.Timer {
	t := time.NewTimer(time.Hour)
	t.Stop()
	return t
}
