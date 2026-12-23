package actions

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/emit/emittest"
	"github.com/repogoapp/host/internal/envsource"
	"github.com/repogoapp/host/internal/redact"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/terminal"
	"github.com/repogoapp/host/internal/testwait"
)

// containRoot contains to one root, the way files.Service does for real.
type containRoot string

func (c containRoot) Contain(path string) (string, error) {
	full, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	root := string(c)
	if full != root && !strings.HasPrefix(full, root+string(os.PathSeparator)) {
		return "", errors.New("outside root")
	}
	return full, nil
}

// harness is a service on a temporary state.db and real terminals, keeping
// every snapshot it announces. bound is the env sources bound on its host.
type harness struct {
	*Service
	dir   string
	db    *store.Store
	terms *terminal.Manager
	bound boundHere

	mu    sync.Mutex
	snaps []Snapshot
}

// boundHere is a host's env sources: each handle's variables.
type boundHere map[string]map[string]string

func (b boundHere) Read(handles []string) map[string]envsource.ReadResult {
	out := map[string]envsource.ReadResult{}
	for _, handle := range handles {
		if vars, ok := b[handle]; ok {
			out[handle] = envsource.ReadResult{OK: true, Vars: vars}
		} else {
			out[handle] = envsource.ReadResult{Error: envsource.NotBound}
		}
	}
	return out
}

type nopTransport struct{}

func (nopTransport) Send(device.ID, string, []byte) error { return nil }

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := &harness{dir: dir, db: db, bound: boundHere{}, terms: terminal.New(containRoot(dir), emit.New(nopTransport{}, func() []device.ID { return nil }, log), log)}
	t.Cleanup(h.terms.Shutdown)
	h.Service = h.open(t)
	return h
}

// open builds a service on the harness's store, as a host starting does.
func (h *harness) open(t *testing.T) *Service {
	t.Helper()
	s, err := New(Deps{
		Paths: containRoot(h.dir), Store: h.db, Terminals: h.terms, Logs: filepath.Join(h.dir, ".logs"),
		EnvSources: h.bound, Ended: func(string) {},
		Events: emittest.Sink{OnAll: func(ev emit.Event) {
			h.mu.Lock()
			h.snaps = append(h.snaps, ev.(Snapshot))
			h.mu.Unlock()
		}},
		Redact: redact.New(),
		Log:    slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Shutdown)
	return s
}

func (h *harness) last() Snapshot {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snaps[len(h.snaps)-1]
}

// status is the run's row as kept.
func (h *harness) status(t *testing.T, id string) store.ActionRun {
	t.Helper()
	run, ok, err := h.db.ActionRun(id)
	if err != nil || !ok {
		t.Fatalf("run %s: %v, found %v", id, err, ok)
	}
	return run
}

func newTestService(t *testing.T) (*Service, string) {
	h := newHarness(t)
	return h.Service, h.dir
}

func write(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "actions.json"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestListWithoutFileIsEmptyNotAnError(t *testing.T) {
	s, dir := newTestService(t)
	snap, err := s.List(dir)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	actions := snap.Actions
	if len(actions) != 0 {
		t.Fatalf("got %d actions, want 0", len(actions))
	}
}

func TestListParsesTheRepogoSchema(t *testing.T) {
	s, dir := newTestService(t)
	write(t, dir, `{"actions":[
		{"name":"build","label":"Build","cmd":"make","group":"CI","timeoutMs":5000},
		{"name":"dev","cmd":"make dev","detach":true,"island":true},
		{"name":"","cmd":"dropped"},
		{"name":"dropped-too"}
	]}`)
	snap, err := s.List(dir)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	actions := snap.Actions
	if len(actions) != 2 {
		t.Fatalf("got %d actions, want 2 (rows without name or cmd drop)", len(actions))
	}
	if actions[0].Label != "Build" || actions[0].TimeoutMs != 5000 || !actions[1].Detach ||
		actions[0].Island || !actions[1].Island {
		t.Fatalf("schema did not round-trip: %+v", actions)
	}
}

func TestEnvFromThenEnvSetTheRunsVariables(t *testing.T) {
	h := newHarness(t)
	h.bound["here"] = map[string]string{"A": "here"}
	write(t, h.dir, `{"actions":[
		{"name":"vars","cmd":"echo $A $B $C $D","envFrom":["here","sent","gone"],"env":{"C":"inline"}}
	]}`)
	sent := map[string]map[string]string{
		"here":   {"A": "phone"},
		"sent":   {"B": "3", "C": "handle"},
		"unused": {"D": "not named by the action"},
	}
	result, err := h.Run(t.Context(), "phone", h.dir, "vars", sent)
	if err != nil {
		t.Fatal(err)
	}
	// A handle bound here is read here, one bound elsewhere comes from the
	// phone, env wins over both, and a handle the action doesn't name is dropped.
	if got := strings.TrimSpace(result.Stdout); got != "here 3 inline" {
		t.Fatalf("stdout = %q, want %q", got, "here 3 inline")
	}
}

func TestListMalformedIsErrMalformed(t *testing.T) {
	s, dir := newTestService(t)
	write(t, dir, `{"actions": not json`)
	if _, err := s.List(dir); !errors.Is(err, ErrMalformed) {
		t.Fatalf("got %v, want ErrMalformed", err)
	}
}

func TestRunCapturesOutputAndExitCode(t *testing.T) {
	s, dir := newTestService(t)
	write(t, dir, `{"actions":[
		{"name":"hello","cmd":"echo out; echo err 1>&2"},
		{"name":"fails","cmd":"exit 3"}
	]}`)

	result, err := s.Run(context.Background(), "a", dir, "hello", nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(result.Stdout, "out") || !strings.Contains(result.Stderr, "err") {
		t.Fatalf("output not captured: %+v", result)
	}
	if result.ExitCode != 0 {
		t.Fatalf("exit = %d, want 0", result.ExitCode)
	}

	// A non-zero exit is a result, not an error.
	result, err = s.Run(context.Background(), "a", dir, "fails", nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if result.ExitCode != 3 {
		t.Fatalf("exit = %d, want 3", result.ExitCode)
	}
}

func TestRunUnknownActionIsErrUnknownAction(t *testing.T) {
	s, dir := newTestService(t)
	write(t, dir, `{"actions":[{"name":"a","cmd":"true"}]}`)
	if _, err := s.Run(context.Background(), "a", dir, "nope", nil); !errors.Is(err, ErrUnknownAction) {
		t.Fatalf("got %v, want ErrUnknownAction", err)
	}
}

func TestRunTimesOut(t *testing.T) {
	s, dir := newTestService(t)
	write(t, dir, `{"actions":[{"name":"slow","cmd":"sleep 30","timeoutMs":200}]}`)
	start := time.Now()
	if _, err := s.Run(context.Background(), "a", dir, "slow", nil); err == nil {
		t.Fatal("a timed-out run must be an error")
	}
	if time.Since(start) > 10*time.Second {
		t.Fatal("timeout did not fire")
	}
}

func TestCwdCannotEscapeTheProject(t *testing.T) {
	s, dir := newTestService(t)
	write(t, dir, `{"actions":[
		{"name":"escape","cmd":"pwd","cwd":"../../.."},
		{"name":"abs","cmd":"pwd","cwd":"/tmp"}
	]}`)
	if _, err := s.Run(context.Background(), "a", dir, "escape", nil); err == nil {
		t.Fatal("a cwd above the project must be refused")
	}
	if _, err := s.Run(context.Background(), "a", dir, "abs", nil); !errors.Is(err, ErrMalformed) {
		t.Fatalf("an absolute cwd answered %v, want ErrMalformed", err)
	}
}

// A detached run is a row from start to end, announced each time; a second
// start answers with the run already going, and Stop settles it as stopped.
func TestDetachedRunIsKeptAndStopped(t *testing.T) {
	h := newHarness(t)
	write(t, h.dir, `{"actions":[{"name":"bg","cmd":"echo hello; touch ran; sleep 60","detach":true}]}`)

	run, err := h.Start("phone", h.dir, "bg", nil)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if run.Status != store.RunRunning || run.Mode != ModeDetached {
		t.Fatalf("Start = %+v", run)
	}
	if row := h.status(t, run.ID); row.DeviceID != "phone" || row.Cmd == "" || row.PID == 0 {
		t.Fatalf("kept %+v", row)
	}
	if snap := h.last(); len(snap.Runs) != 1 || snap.Runs[0].ID != run.ID {
		t.Fatalf("announced %+v, want the run", snap.Runs)
	}
	again, err := h.Start("other", h.dir, "bg", nil)
	if err != nil || again.ID != run.ID {
		t.Fatalf("second Start = %+v, %v; want the running one", again, err)
	}

	testwait.For(t, "the command to run", func() bool {
		_, err := os.Stat(filepath.Join(h.dir, "ran"))
		return err == nil
	})
	if out, err := h.Output(run.ID); err != nil || !strings.Contains(out.Text, "hello") {
		t.Fatalf("Output = %+v, %v", out, err)
	}
	if err := h.Stop(run.ID); err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "the run to settle", func() bool { return h.status(t, run.ID).Status == store.RunStopped })
	// The row settles before the snapshot announcing it goes out.
	testwait.For(t, "the stopped run to be announced", func() bool {
		snap := h.last()
		return len(snap.Runs) == 1 && snap.Runs[0].Status == store.RunStopped
	})
	if err := h.Stop("not-a-run"); !errors.Is(err, ErrUnknownRun) {
		t.Fatalf("unknown run: %v", err)
	}
}

func TestDetachedExitKeepsItsCode(t *testing.T) {
	h := newHarness(t)
	write(t, h.dir, `{"actions":[{"name":"bg","cmd":"exit 4","detach":true}]}`)
	run, err := h.Start("phone", h.dir, "bg", nil)
	if err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "the run to settle", func() bool { return h.status(t, run.ID).Status != store.RunRunning })
	got := h.status(t, run.ID)
	if got.Status != store.RunExited || got.ExitCode == nil || *got.ExitCode != 4 || got.EndedAt == 0 {
		t.Fatalf("settled %+v, want exited 4", got)
	}
}

// A terminal run settles when its command ends, and its tab stays open with
// the output; closing a tab while the command runs settles it as stopped.
func TestTerminalRunSettlesFromItsTab(t *testing.T) {
	h := newHarness(t)
	write(t, h.dir, `{"actions":[
		{"name":"once","cmd":"exit 5","terminal":true},
		{"name":"server","cmd":"sleep 60","terminal":true}
	]}`)
	once, err := h.Start("phone", h.dir, "once", nil)
	if err != nil {
		t.Fatal(err)
	}
	tab := h.status(t, once.ID).SessionID
	if once.Mode != ModeTerminal || tab == "" {
		t.Fatalf("Start = %+v, want a terminal run", once)
	}
	testwait.For(t, "the command to end", func() bool { return h.status(t, once.ID).Status != store.RunRunning })
	if got := h.status(t, once.ID); got.Status != store.RunExited || got.ExitCode == nil || *got.ExitCode != 5 {
		t.Fatalf("settled %+v, want exited 5", got)
	}
	if !hasTab(h.terms, h.dir, tab) {
		t.Error("the tab closed with its command")
	}

	server, err := h.Start("phone", h.dir, "server", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.terms.Close(h.status(t, server.ID).SessionID); err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "the run to settle", func() bool { return h.status(t, server.ID).Status == store.RunStopped })
}

func hasTab(m *terminal.Manager, dir, id string) bool {
	for _, info := range m.List(dir) {
		if info.SessionID == id {
			return true
		}
	}
	return false
}

// A host starting up adopts a detached run whose process is still the same,
// and marks every other run left running as lost.
func TestRestartAdoptsTheSameProcessAndLosesTheRest(t *testing.T) {
	h := newHarness(t)
	write(t, h.dir, `{"actions":[{"name":"bg","cmd":"sleep 60","detach":true}]}`)
	run, err := h.Start("phone", h.dir, "bg", nil)
	if err != nil {
		t.Fatal(err)
	}
	h.Shutdown() // the host goes; the run does not
	row := h.status(t, run.ID)
	gone := store.ActionRun{ID: "gone", Path: h.dir, Action: "bg", Cmd: "x", Mode: ModeDetached,
		PID: row.PID, PIDStarted: row.PIDStarted + 1, StartedAt: 1}
	if err := h.db.InsertActionRun(gone); err != nil {
		t.Fatal(err)
	}

	next := h.open(t)
	if got := h.status(t, "gone"); got.Status != store.RunLost || got.ExitCode != nil {
		t.Fatalf("a reused pid was taken for the run: %+v", got)
	}
	if got := h.status(t, run.ID); got.Status != store.RunRunning {
		t.Fatalf("the live run was not adopted: %+v", got)
	}
	if err := next.Stop(run.ID); err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "the adopted run to settle", func() bool {
		next.watch()
		return h.status(t, run.ID).Status == store.RunStopped
	})
}

// Each action keeps its newest ended runs and drops the rest with their logs.
func TestEndedRunsArePruned(t *testing.T) {
	h := newHarness(t)
	write(t, h.dir, `{"actions":[{"name":"a","cmd":"true"}]}`)
	var first string
	for i := range KeepRuns + 2 {
		if _, err := h.Run(context.Background(), "phone", h.dir, "a", nil); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			first = h.last().Runs[0].ID
		}
	}
	if _, ok, _ := h.db.ActionRun(first); ok {
		t.Error("the oldest run was kept")
	}
	if runs := h.last().Runs; len(runs) != 1 || runs[0].Status != store.RunExited {
		t.Fatalf("snapshot runs %+v, want the newest ended one", runs)
	}
}

// Recent counts past the runs kept, and drops an action the
// file no longer declares.
func TestRecentCountsEveryRun(t *testing.T) {
	h := newHarness(t)
	write(t, h.dir, `{"actions":[{"name":"gone","cmd":"true"},{"name":"b","cmd":"true"},{"name":"a","cmd":"true"},{"name":"never","cmd":"true"}]}`)
	for _, name := range []string{"gone", "a", "a", "a"} {
		if _, err := h.Run(context.Background(), "phone", h.dir, name, nil); err != nil {
			t.Fatal(err)
		}
	}
	for range KeepRuns {
		if _, err := h.Run(context.Background(), "phone", h.dir, "a", nil); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.Run(context.Background(), "phone", h.dir, "b", nil); err != nil {
		t.Fatal(err)
	}
	write(t, h.dir, `{"actions":[{"name":"b","cmd":"true"},{"name":"a","cmd":"true"},{"name":"never","cmd":"true"}]}`)

	recent, err := h.Recent(h.dir, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 2 || recent[0].Action.Name != "b" || recent[1].Action.Name != "a" {
		t.Fatalf("recent %+v, want b then a", recent)
	}
	if recent[0].Runs != 1 || recent[1].Runs != KeepRuns+3 {
		t.Fatalf("runs b=%d a=%d, want 1 and %d", recent[0].Runs, recent[1].Runs, KeepRuns+3)
	}
	if recent[1].Last.Status != store.RunExited {
		t.Fatalf("a's last run %+v, want exited", recent[1].Last)
	}
}

// The actions run last are kept in the file's order, whichever ran last.
func TestRecentKeepsTheFilesOrder(t *testing.T) {
	var declaredActions []declared
	for _, name := range []string{"a", "b", "c", "d"} {
		declaredActions = append(declaredActions, declared{Action: Action{Name: name}})
	}
	for _, c := range []struct {
		ran  string // oldest first
		want string
	}{
		{"cba", "abc"},
		{"abc", "abc"},
		{"abcd", "bcd"},
		{"dcba", "abc"},
		{"bcda", "acd"},
	} {
		var rows []store.ActionRun
		for i, name := range c.ran {
			rows = append(rows, store.ActionRun{Action: string(name), StartedAt: int64(i + 1)})
		}
		got := ""
		for _, r := range recent(declaredActions, rows, nil, 3) {
			got += r.Action.Name
		}
		if got != c.want {
			t.Errorf("ran %s: %s, want %s", c.ran, got, c.want)
		}
	}
}

// A file far past the cap is refused without reading it whole.
func TestLoadRefusesAnOversizedFile(t *testing.T) {
	s, dir := newTestService(t)
	write(t, dir, `{"actions":[]}`+strings.Repeat(" ", MaxFileBytes))
	if _, err := s.List(dir); !errors.Is(err, ErrMalformed) {
		t.Fatalf("oversized file: %v", err)
	}
}

// A declared timeout is honoured up to MaxRunLife, blocking or detached.
func TestRunLifeIsCapped(t *testing.T) {
	for _, c := range []struct {
		ms   int
		want time.Duration
	}{
		{0, DefaultRunTimeout},
		{1500, 1500 * time.Millisecond},
		{int(24 * time.Hour / time.Millisecond), MaxRunLife},
	} {
		if got := (Action{TimeoutMs: c.ms}).life(DefaultRunTimeout); got != c.want {
			t.Errorf("timeoutMs %d: life %v, want %v", c.ms, got, c.want)
		}
	}
}
