// Package terminal is PTY-backed shell sessions that outlive the connection
// that created them and are shared by every paired device; only the watcher
// set is per device. Bytes are opaque: xterm.js in the client is the emulator.
package terminal

import (
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/files"
	"github.com/repogoapp/host/internal/ids"
	"github.com/repogoapp/host/internal/proctree"
)

const (
	// scrollback is what a reattaching client is shown. Matches the webview's
	// own buffer cap, so the two ends agree on how much history exists.
	scrollbackMax = 100 * 1024

	readBuffer = 32 * 1024

	// flushInterval batches PTY reads into one push. A build's output arrives
	// as thousands of tiny writes, and one relay frame each would spend more
	// time framing than the shell spends producing.
	flushInterval = 16 * time.Millisecond

	// maxSessions is per host, across all devices. Each session is a shell, a
	// PTY and two goroutines; unbounded, a client that creates one per screen
	// leaks them all.
	maxSessions = 16

	maxDim = 500

	// firstSizeWait is how long a new shell waits for the phone's first
	// resize. zsh pads its first prompt to the width it starts with, and the
	// phone can only measure the screen once the session exists, so a shell
	// started at once draws that prompt at a guessed width and leaves a stray
	// `%` line. A session no screen shows starts when this runs out.
	firstSizeWait = 1500 * time.Millisecond

	// watchLease is how long a client keeps being told about a project's tabs
	// after its last renewal; the host cannot see a disconnect through the relay.
	watchLease = 2 * time.Minute
)

var (
	ErrNotFound  = errkind.New(errkind.NotFound, "terminal: no such session")
	ErrTooMany   = errkind.New(errkind.Unavailable, "terminal: too many open sessions")
	ErrNoProject = errkind.New(errkind.Invalid, "terminal: a project directory is required")
)

// Info is one session on the wire: its id, its project folder and when it
// opened, which is the tab order. The phone sizes the PTY itself and keeps
// names locally.
type Info struct {
	SessionID string `json:"session_id"`
	Cwd       string `json:"cwd,omitempty"`
	CreatedAt int64  `json:"created_at"`
	// Running is whether a command has the terminal, as of this answer: a
	// command starting or ending pushes nothing, so list again to know.
	Running bool `json:"running,omitempty"`
}

type Manager struct {
	paths files.Container
	log   *slog.Logger

	// ProjectEnv is added to a shell started in a project folder: the CLI
	// accounts the project picked, as its agents get them. Read as the shell
	// starts, so one already open keeps what it had; nil adds none.
	ProjectEnv func(dir string) []string

	// ShellDir is where the host writes the shell startup files that
	// shorten a zsh prompt (zsh.go); "" starts shells on their own files.
	ShellDir string
	zshOnce  sync.Once
	zshErr   error

	// emit is how a session reports output and exit to its watchers.
	emit *emit.Emitter

	mu       sync.Mutex
	sessions map[string]*session

	// watch is who wants a project's tab set, keyed by project directory, and
	// under "" who wants every project's. Separate from session watchers
	// because a client shows the tab strip before attaching.
	watch map[string]map[device.ID]time.Time
}

type session struct {
	id        string
	cwd       string
	shell     string
	cols      int
	rows      int
	createdAt time.Time

	// pty is the shell's terminal and proc the shell on it; cmd says what
	// to start, its path, arguments, folder and environment. pty and proc are
	// set by launch: read them only after it.
	pty  console
	proc shellProcess
	cmd  *exec.Cmd

	// launchOnce starts the shell, launched closes when it has started or
	// never will, and launchErr is why it didn't.
	launchOnce sync.Once
	launched   chan struct{}
	launchErr  error
	// cancelled is a close that came before the shell started.
	cancelled bool

	mu         sync.Mutex
	scrollback []byte
	pending    []byte
	watchers   map[device.ID]struct{}
	done       bool
}

func New(paths files.Container, emit *emit.Emitter, log *slog.Logger) *Manager {
	return &Manager{
		paths: paths, emit: emit, log: log,
		sessions: map[string]*session{},
		watch:    map[string]map[device.ID]time.Time{},
	}
}

// console is a shell's terminal: what it prints, what it reads, and its
// size. A pseudo-terminal on Unix (console_unix.go), a pseudo console on
// Windows (console_windows.go).
type console interface {
	io.ReadWriteCloser
	Resize(cols, rows int) error
	// Running is whether something other than the shell, by its pid, has the
	// console; true when it can't tell.
	Running(shell int) bool
}

// shellProcess is the shell running on a console.
type shellProcess interface {
	Pid() int
	// Wait reaps the shell and is its exit code, -1 when it has none.
	Wait() int
}

// LoginShell is the user's own shell, which is what their terminal would run.
// Containers often start the host without SHELL and without zsh, so it falls
// back to the first shell on PATH. On Windows it is PowerShell: pwsh, then
// the Windows PowerShell every install has, then cmd.
func LoginShell() string {
	if runtime.GOOS == "windows" {
		for _, name := range []string{"pwsh.exe", "powershell.exe"} {
			if path, err := exec.LookPath(name); err == nil {
				return path
			}
		}
		return "cmd.exe"
	}
	if shell := os.Getenv("SHELL"); shell != "" {
		if _, err := os.Stat(shell); err == nil {
			return shell
		}
	}
	for _, name := range []string{"zsh", "bash", "sh"} {
		if path, err := exec.LookPath(name); err == nil {
			return path
		}
	}
	return "/bin/sh"
}

// Environ is the host's environment, without the terminal app's it was started
// from, with vars over it (exec keeps a repeated key's last value). A host
// started from Apple's Terminal would otherwise hand every shell its window's
// TERM_SESSION_ID, and macOS's zshrc would print "Restored session" and share
// one saved history across them all.
func Environ(vars map[string]string) []string {
	var env []string
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if key == "TERM_PROGRAM" || key == "TERM_PROGRAM_VERSION" || key == "TERM_SESSION_ID" ||
			strings.HasPrefix(key, "SHELL_SESSION_") {
			continue
		}
		env = append(env, kv)
	}
	for key, value := range vars {
		env = append(env, key+"="+value)
	}
	return env
}

// ptyEnv is added for a shell on a RepoGo console. TERM_PROGRAM lets a
// user's ~/.zshrc tell RepoGo's terminal apart from their own.
var ptyEnv = []string{"TERM=xterm-256color", "COLORTERM=truecolor", "TERM_PROGRAM=RepoGo"}

// Create opens a shell in a project directory and attaches the caller. The
// shell starts at the first resize, or after firstSizeWait at the size given
// here.
func (m *Manager) Create(caller device.ID, cwd string, cols, rows int) (Info, error) {
	if cwd == "" {
		return Info{}, ErrNoProject
	}
	dir, err := m.paths.Contain(cwd)
	if err != nil {
		return Info{}, err
	}
	cols, rows = clamp(cols, 80), clamp(rows, 24)

	if m.Open() >= maxSessions {
		return Info{}, ErrTooMany
	}

	// A login shell with the user's dotfiles, so their PATH, aliases and
	// installed agent CLIs are all there.
	shell := LoginShell()
	cmd := exec.Command(shell, loginArgs(shell)...)
	cmd.Dir = dir
	cmd.Env = append(append(Environ(nil), ptyEnv...), m.shellEnv(shell)...)
	if m.ProjectEnv != nil {
		cmd.Env = append(cmd.Env, m.ProjectEnv(dir)...)
	}

	s := newSession(dir, shell, cmd, cols, rows)
	s.watchers[caller] = struct{}{}
	m.add(s)
	m.changed(s.cwd)
	time.AfterFunc(firstSizeWait, func() { m.launchOrDrop(s) })
	m.log.Info("terminal: session opened", "session", s.id, "cwd", dir, "shell", shell)
	return s.info(), nil
}

func newSession(cwd, shell string, cmd *exec.Cmd, cols, rows int) *session {
	return &session{
		id: ids.New(), cwd: cwd, shell: shell, cols: cols, rows: rows,
		createdAt: time.Now(), cmd: cmd,
		watchers: map[device.ID]struct{}{},
		launched: make(chan struct{}),
	}
}

// add lists a session, before its shell starts, so the shell can't end
// before it is there to be forgotten.
func (m *Manager) add(s *session) {
	m.mu.Lock()
	m.sessions[s.id] = s
	m.mu.Unlock()
}

var errCancelled = errkind.New(errkind.NotFound, "terminal: closed before it started")

// launch starts the session's command on a new PTY at the size it has by
// now, the first time it is called; later calls wait for that one and
// answer the same.
func (m *Manager) launch(s *session) error {
	s.launchOnce.Do(func() {
		defer close(s.launched)
		s.mu.Lock()
		cancelled, cols, rows := s.cancelled, s.cols, s.rows
		s.mu.Unlock()
		if cancelled {
			s.launchErr = errCancelled
			return
		}
		con, proc, err := startConsole(s.cmd, cols, rows)
		if err != nil {
			s.launchErr = fmt.Errorf("terminal: start %s: %w", s.shell, err)
			return
		}
		s.pty, s.proc = con, proc
		go m.pump(s)
		go m.flush(s)
	})
	return s.launchErr
}

// launchOrDrop launches a shell and closes its tab when it can't start.
func (m *Manager) launchOrDrop(s *session) {
	if err := m.launch(s); err != nil {
		if err != errCancelled {
			m.log.Warn("terminal: shell did not start", "session", s.id, "err", err)
		}
		m.drop(s)
	}
}

// List is the sessions in one project, or every session when cwd is empty.
// Oldest first, which is the tab order, so every client agrees without storing
// one.
func (m *Manager) List(cwd string) []Info {
	if cwd != "" {
		if dir, err := m.paths.Contain(cwd); err == nil {
			cwd = dir
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Info, 0, len(m.sessions))
	for _, s := range m.sessions {
		if cwd == "" || s.cwd == cwd {
			out = append(out, s.info())
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out
}

// Subscribe asks to be told when a project's tab set changes, or with an
// empty cwd when any project's does, and renews the lease. Calling it again
// with the same project is how a client stays subscribed — same shape as
// internal/projectwatch, for the same reason.
func (m *Manager) Subscribe(caller device.ID, cwd string) error {
	dir, err := m.watchKey(cwd)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.watch[dir] == nil {
		m.watch[dir] = map[device.ID]time.Time{}
	}
	m.watch[dir][caller] = time.Now().Add(watchLease)
	return nil
}

func (m *Manager) Unsubscribe(caller device.ID, cwd string) {
	dir, err := m.watchKey(cwd)
	if err != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.watch[dir], caller)
	if len(m.watch[dir]) == 0 {
		delete(m.watch, dir)
	}
}

// watchKey is the watch map's key: the contained project folder, or "" for
// every project.
func (m *Manager) watchKey(cwd string) (string, error) {
	if cwd == "" {
		return "", nil
	}
	return m.paths.Contain(cwd)
}

// changed pushes a project's whole tab set to its watchers, and every
// session to those watching every project; a snapshot cannot drift the way
// a replayed delta can.
func (m *Manager) changed(cwd string) {
	m.announce(cwd)
	m.announce("")
}

func (m *Manager) announce(key string) {
	m.mu.Lock()
	now := time.Now()
	watchers := make([]device.ID, 0, len(m.watch[key]))
	for id, expiry := range m.watch[key] {
		if expiry.Before(now) {
			delete(m.watch[key], id)
			continue
		}
		watchers = append(watchers, id)
	}
	m.mu.Unlock()
	if len(watchers) == 0 {
		return
	}

	ev := Changed{Cwd: key, Sessions: m.List(key)}
	for _, id := range watchers {
		_ = m.emit.To(id, ev)
	}
}

// Attach subscribes the caller to a session's output and returns the scrollback
// it missed, snapshotted under the append lock so no chunk is lost or doubled.
// Its terminal queries are left out: the client's terminal would answer them
// again, and the shell would read the answers as typed.
func (m *Manager) Attach(caller device.ID, id string) ([]byte, error) {
	s, err := m.lookup(id)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.watchers[caller] = struct{}{}
	// Everything except what has not been flushed yet. The unflushed tail is
	// in the scrollback AND still queued for the next push, so returning it
	// here too would print those bytes twice on the attaching client.
	held := min(len(s.pending), len(s.scrollback))
	snapshot := s.scrollback[:len(s.scrollback)-held]
	buffered := make([]byte, len(snapshot))
	copy(buffered, snapshot)
	s.mu.Unlock()
	return withoutQueries(buffered), nil
}

// Detach stops pushing to one device without touching the shell. A session
// that already exited is detached; the two race.
func (m *Manager) Detach(caller device.ID, id string) error {
	s, err := m.lookup(id)
	if err != nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.watchers, caller)
	return nil
}

// Input writes keystrokes to the shell. Raw bytes, including control
// characters: ^C is 0x03 and nothing here needs to know that.
func (m *Manager) Input(id string, data []byte) error {
	s, err := m.lookup(id)
	if err != nil {
		return err
	}
	// Keystrokes wait for the shell rather than starting it at a guessed size.
	<-s.launched
	if s.launchErr != nil {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if _, err := s.pty.Write(data); err != nil {
		return fmt.Errorf("terminal: write: %w", err)
	}
	return nil
}

func (m *Manager) Resize(id string, cols, rows int) error {
	s, err := m.lookup(id)
	if err != nil {
		return err
	}
	cols, rows = clamp(cols, 80), clamp(rows, 24)
	s.mu.Lock()
	s.cols, s.rows = cols, rows
	s.mu.Unlock()
	// The first size starts the shell at it; after that this is a resize.
	if err := m.launch(s); err != nil {
		m.drop(s)
		return nil
	}
	if err := s.pty.Resize(cols, rows); err != nil {
		return fmt.Errorf("terminal: resize: %w", err)
	}
	return nil
}

// Close ends the shell. The pump sees the PTY end and announces the exit, so
// closing and the process dying on its own take the same path; closing one
// that already exited is success, since the two race.
func (m *Manager) Close(id string) error {
	s, err := m.lookup(id)
	if err != nil {
		return nil
	}
	return m.stop(s)
}

// stop ends a running shell, or one not started yet before it starts.
func (m *Manager) stop(s *session) error {
	s.mu.Lock()
	s.cancelled = true
	s.mu.Unlock()
	if err := m.launch(s); err != nil {
		m.drop(s)
		return nil
	}
	s.end()
	return s.pty.Close()
}

// killGrace is how long a hung-up shell has to pass the signal on to its jobs.
const killGrace = 2 * time.Second

// open reports whether the session is still running.
func (s *session) open() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.done
}

// end hangs up the shell's whole process group, so a shell passes the HUP to
// the jobs it started, then kills whatever ignored it. A plain kill of the
// shell leaves `npm run dev &` running on its port with no tab to find it.
func (s *session) end() {
	if s.proc == nil {
		return
	}
	// The PTY started the shell as a session leader, so its pid is the group.
	pgid := s.proc.Pid()
	_ = proctree.Signal(pgid, syscall.SIGHUP)
	time.AfterFunc(killGrace, func() { _ = proctree.Kill(pgid) })
}

// Open is how many terminals there are, for the limit on them.
func (m *Manager) Open() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.sessions)
}

// Running is how many terminals are running something: what a restart would
// cut off. One at its prompt isn't, though its scrollback goes with it.
func (m *Manager) Running() int {
	m.mu.Lock()
	all := slices.Collect(maps.Values(m.sessions))
	m.mu.Unlock()
	n := 0
	for _, s := range all {
		if s.running() {
			n++
		}
	}
	return n
}

// running is whether a command, not the shell, has the terminal. A command
// left in the background (&) doesn't have it, so it isn't counted.
func (s *session) running() bool {
	select {
	case <-s.launched:
	default:
		return false // no shell until the first resize
	}
	return s.proc != nil && s.pty.Running(s.proc.Pid())
}

// Shutdown kills every shell. Called when the host itself is going away, where
// leaving orphaned logins attached to a closed PTY helps nobody.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	all := make([]*session, 0, len(m.sessions))
	for _, s := range m.sessions {
		all = append(all, s)
	}
	m.mu.Unlock()

	for _, s := range all {
		_ = m.stop(s)
	}
}

func (m *Manager) lookup(id string) (*session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.sessions[id]
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	return s, nil
}

// pump reads the PTY until the shell ends.
func (m *Manager) pump(s *session) {
	buf := make([]byte, readBuffer)
	for {
		n, err := s.pty.Read(buf)
		if n > 0 {
			s.mu.Lock()
			s.scrollback = appendCapped(s.scrollback, buf[:n])
			s.pending = append(s.pending, buf[:n]...)
			s.mu.Unlock()
		}
		if err != nil {
			m.finish(s)
			return
		}
	}
}

// flush pushes whatever the pump has accumulated, at most once per tick.
func (m *Manager) flush(s *session) {
	t := time.NewTicker(flushInterval)
	defer t.Stop()
	for range t.C {
		s.mu.Lock()
		if s.done {
			s.mu.Unlock()
			return
		}
		chunk := s.pending
		s.pending = nil
		s.mu.Unlock()

		if len(chunk) > 0 {
			m.push(s, Output{SessionID: s.id, Data: chunk})
		}
	}
}

// finish drains what is left, reports the exit, and forgets the session.
func (m *Manager) finish(s *session) {
	s.mu.Lock()
	if s.done {
		s.mu.Unlock()
		return
	}
	s.done = true
	chunk := s.pending
	s.pending = nil
	s.mu.Unlock()

	if len(chunk) > 0 {
		m.push(s, Output{SessionID: s.id, Data: chunk})
	}

	code := s.proc.Wait()
	_ = s.pty.Close()
	m.forget(s, code)
}

// drop forgets a session whose shell never started.
func (m *Manager) drop(s *session) {
	s.mu.Lock()
	if s.done {
		s.mu.Unlock()
		return
	}
	s.done = true
	s.mu.Unlock()
	m.forget(s, -1)
}

// forget removes an ended session and tells every client its tab is gone.
func (m *Manager) forget(s *session, code int) {
	m.mu.Lock()
	delete(m.sessions, s.id)
	m.mu.Unlock()

	m.log.Info("terminal: session closed", "session", s.id, "exit", code)
	m.push(s, Exit{SessionID: s.id, ExitCode: code})
	// The tab is gone on every client, not just the ones watching this shell.
	m.changed(s.cwd)
}

// push fans one message out to the attached devices. A device the transport
// cannot reach is dropped rather than retried: it will attach again and get the
// scrollback, which is a better answer than a queue that grows forever.
func (m *Manager) push(s *session, ev emit.Event) {
	s.mu.Lock()
	watchers := make([]device.ID, 0, len(s.watchers))
	for id := range s.watchers {
		watchers = append(watchers, id)
	}
	s.mu.Unlock()

	for _, id := range watchers {
		if err := m.emit.To(id, ev); err != nil {
			s.mu.Lock()
			delete(s.watchers, id)
			s.mu.Unlock()
		}
	}
}

func (s *session) info() Info {
	return Info{SessionID: s.id, Cwd: s.cwd, CreatedAt: s.createdAt.UnixMilli(), Running: s.running()}
}

// appendCapped keeps the tail. Reallocating the whole buffer on every read
// would be quadratic on a chatty session, so it only copies once the cap is hit.
func appendCapped(buf, next []byte) []byte {
	buf = append(buf, next...)
	if len(buf) > scrollbackMax {
		buf = append(buf[:0], buf[len(buf)-scrollbackMax:]...)
	}
	return buf
}

func clamp(n, fallback int) int {
	if n <= 0 {
		return fallback
	}
	return min(n, maxDim)
}
