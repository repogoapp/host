package permissions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/errkind"
)

// ID names a permission.
type ID string

const (
	// IDAppControl lets the host drive other apps' menus and windows:
	// Skydive, window controls, swipes between spaces.
	IDAppControl ID = "app_control"
)

// Granted is each permission and whether this Mac allows the host it.
type Granted map[ID]bool

// Permission is one permission as the CLI shows it.
type Permission struct {
	ID      ID     `json:"id"`
	Granted bool   `json:"granted"`
	Steps   string `json:"steps"`
}

var ErrUnknown = errkind.New(errkind.Invalid, "unknown permission")

// Now is each permission as this process sees it, app control for the apps
// in targets (any app with none). macOS settles a process's answer when it
// starts, so a running host can miss a grant: Probe asks a fresh one. It
// asks macOS in this process, which can crash it: only the probe calls it;
// the host uses Held.
func Now(targets []string) Granted {
	return Granted{IDAppControl: MayControl(targets, false)}
}

// current is the answer the host started with (heldFirst), replaced in tests.
var current = heldFirst

// Service watches for a permission the user grants after the host started,
// and restarts the host to use it.
type Service struct {
	// Probe is each permission as a fresh process sees it, app control for
	// the apps in targets.
	Probe func(ctx context.Context, targets []string) (Granted, error)
	// AskProbe is Probe that also asks macOS for what's missing (ExecAsk):
	// the ask runs in its own process too, as the check can crash the one
	// that makes it. Nil asks nothing and answers not granted.
	AskProbe func(ctx context.Context, targets []string) (Granted, error)
	// Targets is the apps the host needs control of, none for any: on 27.3
	// and later control is granted app by app, so a grant for one more app
	// changes nothing "any" would see. Nil is none.
	Targets func() []string
	// Busy is whether a restart would cut off running work; Guard then stops
	// new chat turns starting until the restart, failing if one just did.
	Busy  func() bool
	Guard func() error
	// Restart shuts the host down and starts it again, nil when it can't.
	Restart func()
	Log     *slog.Logger

	mu       sync.Mutex
	watching bool
	stop     chan struct{}
}

// How long Watch waits for a grant after an ask, how often it looks, and how
// often it looks again for running work to end. Vars for tests.
var (
	watchFor    = 15 * time.Minute
	watchEvery  = 3 * time.Second
	waitForIdle = 5 * time.Second
)

// Enable starts the service: the steps say the host restarts by itself.
func (s *Service) Enable() {
	s.stop = make(chan struct{})
	restartsItself.Store(s.Restart != nil)
}

// Close stops watching.
func (s *Service) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stop != nil {
		close(s.stop)
		s.stop = nil
	}
}

// List is each permission, fresh: what the user allowed since the host
// started counts.
func (s *Service) List(ctx context.Context) []Permission {
	granted, err := s.Probe(ctx, s.targets())
	if err != nil {
		s.Log.Debug("permissions: probe failed, answering as this process sees it", "err", err)
		granted = heldNow(s.targets())
	}
	return []Permission{
		{ID: IDAppControl, Granted: granted[IDAppControl], Steps: AppControl("apps for Skydive and window controls")},
	}
}

// Ask asks macOS for a permission the host lacks, opens its page in System
// Settings when open is set (someone at the Mac asked), and watches for the
// grant. Asking for one already granted does nothing.
func (s *Service) Ask(ctx context.Context, id ID, open bool) error {
	var page string
	switch id {
	case IDAppControl:
		if s.AskProbe != nil {
			granted, err := s.AskProbe(ctx, s.targets())
			if err != nil {
				s.Log.Debug("permissions: ask probe failed", "err", err)
			} else if granted[IDAppControl] {
				return nil
			}
		}
		page = "x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility"
	default:
		return ErrUnknown.Errorf("%q", id)
	}
	s.Log.Info("permissions: asked macOS", "permission", id)
	if open {
		if err := exec.CommandContext(ctx, "open", page).Run(); err != nil {
			s.Log.Warn("permissions: couldn't open System Settings", "err", err)
		}
	}
	s.Watch()
	return nil
}

// AskOnce asks macOS for a permission the host lacks once ever, as a feature
// first needs it: before 27.3 each ask shows the dialog again, and a no is an
// answer. It then only watches, for a grant made in System Settings.
func (s *Service) AskOnce(ctx context.Context, id ID) {
	if heldNow(s.targets())[id] {
		return
	}
	marker, err := askedMarker(id)
	if err == nil {
		if _, err := os.Stat(marker); err == nil {
			s.Watch()
			return
		}
		_ = apphome.WriteFile(marker, nil, 0o600)
	}
	if err := s.Ask(ctx, id, false); err != nil {
		s.Log.Warn("permissions: couldn't ask", "permission", id, "err", err)
	}
}

// MarkAsked records that the user already answered for id, as a no at
// repogo's setup question: AskOnce then only watches.
func MarkAsked(id ID) {
	if marker, err := askedMarker(id); err == nil {
		_ = apphome.WriteFile(marker, nil, 0o600)
	}
}

func askedMarker(id ID) (string, error) { return apphome.Path("permissions-asked-" + string(id)) }

func (s *Service) targets() []string {
	if s.Targets == nil {
		return nil
	}
	return s.Targets()
}

// Watch looks for a permission granted since the host started, for a while
// after an ask, and restarts the host to use it once nothing is running.
func (s *Service) Watch() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.watching || s.stop == nil || s.Restart == nil {
		return
	}
	s.watching = true
	go s.watch(s.stop)
}

func (s *Service) watch(stop chan struct{}) {
	defer func() {
		s.mu.Lock()
		s.watching = false
		s.mu.Unlock()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), watchFor)
	defer cancel()
	tick := time.NewTicker(watchEvery)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		targets := s.targets()
		fresh, err := s.Probe(ctx, targets)
		if err != nil {
			s.Log.Debug("permissions: probe failed", "err", err)
			continue
		}
		if id, ok := newlyGranted(current(targets), fresh); ok {
			if restartedFor(id) {
				// The restarted host still doesn't see it: restarting again won't help.
				s.Log.Warn("permissions: granted, but a restart for it didn't take; not restarting again", "permission", id)
				return
			}
			s.Log.Info("permissions: granted since the host started; restarting to use it once idle", "permission", id)
			s.restartWhenIdle(stop, id)
			return
		}
	}
}

// newlyGranted is a permission a fresh process has and this one doesn't.
func newlyGranted(now, fresh Granted) (ID, bool) {
	for _, id := range []ID{IDAppControl} {
		if fresh[id] && !now[id] {
			return id, true
		}
	}
	return "", false
}

// restartWhenIdle restarts once nothing is running, with new chat turns
// held off until it does.
func (s *Service) restartWhenIdle(stop chan struct{}, id ID) {
	for s.Busy() || (s.Guard != nil && s.Guard() != nil) {
		select {
		case <-stop:
			return
		case <-time.After(waitForIdle):
		}
	}
	noteRestart(id)
	s.Restart()
}

// restartLoopWindow is how long a restart for a permission is remembered.
const restartLoopWindow = time.Hour

type restartRecord struct {
	ID ID        `json:"id"`
	At time.Time `json:"at"`
}

// noteRestart remembers the permission a restart is for.
func noteRestart(id ID) {
	path, err := apphome.Path("permissions-restart.json")
	if err != nil {
		return
	}
	data, _ := json.Marshal(restartRecord{ID: id, At: time.Now()})
	_ = apphome.WriteFile(path, data, 0o600)
}

// restartedFor is whether the host already restarted for id lately.
func restartedFor(id ID) bool {
	path, err := apphome.Path("permissions-restart.json")
	if err != nil {
		return false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	var n restartRecord
	return json.Unmarshal(data, &n) == nil && n.ID == id && time.Since(n.At) < restartLoopWindow
}

// ProbeArg is the argument that runs the host's binary as a probe, and AskArg
// as one that also asks macOS for what's missing.
const (
	ProbeArg = "--permissions-probe"
	AskArg   = "--permissions-ask"
)

// ExecProbe asks the host's own binary, started fresh, for each permission.
// Started by the host, macOS holds the host responsible for it, so its
// answer is the host's, including a grant made after the host started.
func ExecProbe(ctx context.Context, targets []string) (Granted, error) {
	return execProbe(ctx, ProbeArg, targets)
}

// ExecAsk is ExecProbe asking macOS for what's missing, as Ask does.
func ExecAsk(ctx context.Context, targets []string) (Granted, error) {
	return execProbe(ctx, AskArg, targets)
}

func execProbe(ctx context.Context, arg string, targets []string) (Granted, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, exe, arg, strings.Join(targets, ",")).Output()
	if err != nil {
		return nil, fmt.Errorf("permissions probe: %w", err)
	}
	var g Granted
	if err := json.Unmarshal(out, &g); err != nil {
		return nil, err
	}
	if g == nil {
		return nil, errors.New("permissions probe answered nothing")
	}
	return g, nil
}

// PrintProbe is the probe's side: each permission, as JSON on stdout, app
// control for the comma-separated apps in targets. With ask, it asks macOS
// for what's missing first (AskArg).
func PrintProbe(targets string, ask bool) error {
	var ids []string
	if targets != "" {
		ids = strings.Split(targets, ",")
	}
	if ask {
		return json.NewEncoder(os.Stdout).Encode(Granted{IDAppControl: MayControl(ids, true)})
	}
	return json.NewEncoder(os.Stdout).Encode(Now(ids))
}
