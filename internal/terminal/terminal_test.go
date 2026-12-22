package terminal_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/terminal"
	"github.com/repogoapp/host/internal/testwait"
)

// roots stands in for the files service: whatever it contains is a project.
type roots struct{ dir string }

func (r roots) Contain(path string) (string, error) { return r.dir, nil }

// collector records what would have gone out on the push lane.
type collector struct {
	mu      sync.Mutex
	out     strings.Builder
	exit    chan int
	changed chan changedPush
}

// changedPush is one tab-set announcement: who heard it, and how many tabs it
// said the project has.
type changedPush struct {
	to    device.ID
	count int
}

func newCollector() *collector {
	return &collector{exit: make(chan int, 1), changed: make(chan changedPush, 8)}
}

// Send decodes what a client would: the events as JSON off the wire.
func (c *collector) Send(to device.ID, method string, payload []byte) error {
	switch method {
	case "terminals.output":
		var ev terminal.Output
		_ = json.Unmarshal(payload, &ev)
		c.mu.Lock()
		c.out.Write(ev.Data)
		c.mu.Unlock()
	case "terminals.exit":
		var ev terminal.Exit
		_ = json.Unmarshal(payload, &ev)
		select {
		case c.exit <- ev.ExitCode:
		default:
		}
	case "terminals.changed":
		var ev terminal.Changed
		_ = json.Unmarshal(payload, &ev)
		select {
		case c.changed <- changedPush{to: to, count: len(ev.Sessions)}:
		default:
		}
	}
	return nil
}

// emitter wraps the collector as what Manager takes.
func (c *collector) emitter() *emit.Emitter {
	return emit.New(c, func() []device.ID { return nil }, quiet())
}

func (c *collector) text() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.String()
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestSessionRunsCommandsAndReplaysScrollback(t *testing.T) {
	c := newCollector()
	m := terminal.New(roots{t.TempDir()}, c.emitter(), quiet())
	t.Cleanup(m.Shutdown)

	info, err := m.Create("phone", "/anywhere", 80, 24)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if info.SessionID == "" || info.CreatedAt == 0 {
		t.Fatalf("create returned an unusable session: %+v", info)
	}

	if err := m.Input(info.SessionID, []byte("echo repogo-marker\n")); err != nil {
		t.Fatalf("input: %v", err)
	}
	testwait.For(t, "the marker in the output", func() bool { return strings.Contains(c.text(), "repogo-marker") })

	// A second device attaching gets the history it missed — the whole reason
	// the buffer lives on the host.
	buffered, err := m.Attach("ipad", info.SessionID)
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	if !strings.Contains(string(buffered), "repogo-marker") {
		t.Fatalf("scrollback lost the session's output: %q", buffered)
	}

	if got := m.List(""); len(got) != 1 || got[0].SessionID != info.SessionID {
		t.Fatalf("list did not report the open session: %+v", got)
	}
}

// zsh pads its first prompt to the width it starts with, so the shell waits
// for the phone's first size instead of starting at the one guessed at create.
// The stand-in shell prints the size it started at.
func TestShellStartsAtTheFirstResize(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("stty is Unix")
	}
	shell := filepath.Join(t.TempDir(), "shell")
	script := "#!/bin/sh\necho \"start=$(stty size)\"\nexec /bin/sh\n"
	if err := os.WriteFile(shell, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", shell)
	c := newCollector()
	m := terminal.New(roots{t.TempDir()}, c.emitter(), quiet())
	t.Cleanup(m.Shutdown)

	info, err := m.Create("phone", "/anywhere", 80, 24)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := m.Resize(info.SessionID, 33, 11); err != nil {
		t.Fatalf("resize: %v", err)
	}
	testwait.For(t, "the shell's first size", func() bool { return strings.Contains(c.text(), "start=") })
	if !strings.Contains(c.text(), "start=11 33") {
		t.Fatalf("the shell started before its size came: %q", c.text())
	}
}

// A tab closed before its shell starts never starts one.
func TestCloseBeforeTheShellStarts(t *testing.T) {
	c := newCollector()
	m := terminal.New(roots{t.TempDir()}, c.emitter(), quiet())
	t.Cleanup(m.Shutdown)

	info, err := m.Create("phone", "/anywhere", 80, 24)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := m.Close(info.SessionID); err != nil {
		t.Fatalf("close: %v", err)
	}
	select {
	case <-c.exit:
	case <-time.After(10 * time.Second):
		t.Fatal("no terminals.exit push after close")
	}
	if got := m.List(""); len(got) != 0 {
		t.Fatalf("the closed tab is still listed: %+v", got)
	}
	if err := m.Resize(info.SessionID, 40, 10); err == nil {
		t.Fatal("a closed tab still took a resize")
	}
}

// The tab strip is the host's, so a shell one device opens has to show up on
// another device that never asked for it.
func TestTabSetIsAnnouncedToEveryWatcher(t *testing.T) {
	dir := t.TempDir()
	c := newCollector()
	m := terminal.New(roots{dir}, c.emitter(), quiet())
	t.Cleanup(m.Shutdown)

	if err := m.Subscribe("ipad", dir); err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	info, err := m.Create("phone", dir, 80, 24)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if got := waitChanged(t, c); got.to != "ipad" || got.count != 1 {
		t.Fatalf("the watcher was told %+v, want one tab for ipad", got)
	}

	if err := m.Close(info.SessionID); err != nil {
		t.Fatalf("close: %v", err)
	}
	if got := waitChanged(t, c); got.count != 0 {
		t.Fatalf("closing left the watcher on %d tabs", got.count)
	}
}

func waitChanged(t *testing.T, c *collector) changedPush {
	t.Helper()
	select {
	case got := <-c.changed:
		return got
	case <-time.After(10 * time.Second):
		t.Fatal("no terminals.changed push")
		return changedPush{}
	}
}

func TestCloseEndsTheSessionAndAnnouncesIt(t *testing.T) {
	c := newCollector()
	m := terminal.New(roots{t.TempDir()}, c.emitter(), quiet())
	t.Cleanup(m.Shutdown)

	info, err := m.Create("phone", "/anywhere", 80, 24)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := m.Close(info.SessionID); err != nil {
		t.Fatalf("close: %v", err)
	}

	select {
	case <-c.exit:
	case <-time.After(10 * time.Second):
		t.Fatal("no terminals.exit push after close")
	}
	if err := m.Input(info.SessionID, []byte("x")); err == nil {
		t.Fatal("a closed session still accepted input")
	}
}

// A container can start the host with SHELL unset or naming a shell it lacks.
func TestLoginShellFallsBackToAShellThatExists(t *testing.T) {
	for _, value := range []string{"", "/nonexistent/zsh"} {
		t.Setenv("SHELL", value)
		shell := terminal.LoginShell()
		if _, err := os.Stat(shell); err != nil {
			t.Fatalf("SHELL=%q: LoginShell() = %q, which doesn't exist", value, shell)
		}
	}
}

// The Terminal tab's project list counts every project's shells, so a
// watcher of every project hears any project's change, with each session's
// folder.
func TestEveryProjectWatcherHearsEachProject(t *testing.T) {
	dir := t.TempDir()
	c := newCollector()
	m := terminal.New(roots{dir}, c.emitter(), quiet())
	t.Cleanup(m.Shutdown)

	if err := m.Subscribe("ipad", ""); err != nil {
		t.Fatalf("subscribe to every project: %v", err)
	}
	info, err := m.Create("phone", dir, 80, 24)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if got := waitChanged(t, c); got.to != "ipad" || got.count != 1 {
		t.Fatalf("the watcher was told %+v, want one tab for ipad", got)
	}
	if got := m.List(""); len(got) != 1 || got[0].Cwd != info.Cwd || info.Cwd == "" {
		t.Fatalf("list lost the session's folder: %+v, created %+v", got, info)
	}

	m.Unsubscribe("ipad", "")
	if err := m.Close(info.SessionID); err != nil {
		t.Fatalf("close: %v", err)
	}
	select {
	case got := <-c.changed:
		t.Fatalf("an unsubscribed watcher was told %+v", got)
	case <-time.After(200 * time.Millisecond):
	}
}

// A terminal at its prompt holds no restart; one with a command on it does,
// until the command ends.
func TestRunningCountsTerminalsWithACommand(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a pseudo console can't tell")
	}
	t.Setenv("SHELL", "/bin/sh")
	c := newCollector()
	m := terminal.New(roots{t.TempDir()}, c.emitter(), quiet())
	t.Cleanup(m.Shutdown)
	info, err := m.Create("phone", "/anywhere", 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	if got := m.Running(); got != 0 {
		t.Fatalf("%d running before the shell started", got)
	}
	if err := m.Input(info.SessionID, []byte("echo at-prompt; cat\n")); err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "the command to have the terminal", func() bool { return m.Running() == 1 })
	if !m.List("")[0].Running {
		t.Fatal("the list doesn't say the command is running")
	}
	if err := m.Input(info.SessionID, []byte{4}); err != nil { // ⌃D ends cat
		t.Fatal(err)
	}
	testwait.For(t, "the prompt to have it back", func() bool { return m.Running() == 0 })
	if list := m.List(""); len(list) != 1 || list[0].Running {
		t.Fatalf("after its command the list has %+v, want the terminal at its prompt", list)
	}
}
