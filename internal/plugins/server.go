package plugins

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/outcome"
)

// The plugins server is the SDK's `run.ts serve`: one Bun process for every
// project, answering one JSON object per line on a Unix socket.

const (
	startTimeout = 10 * time.Second
	dialEvery    = 50 * time.Millisecond
)

var errServerGone = errors.New("plugins: the plugins server stopped")

// wireError is the SDK's error, field errors keyed in its own camelCase.
type wireError struct {
	Code        string            `json:"code"`
	Message     string            `json:"message"`
	FieldErrors map[string]string `json:"fieldErrors,omitempty"`
}

func (e *wireError) toError() *outcome.Failure {
	if e == nil {
		return nil
	}
	return &outcome.Failure{Code: e.Code, Message: e.Message, FieldErrors: e.FieldErrors}
}

// line is anything the server sends: a reply has an id, a push a method.
type line struct {
	ID     *int            `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *wireError      `json:"error"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type reply struct {
	result json.RawMessage
	err    *wireError
}

// hostCall is a plugin's ctx.host, which the server sends up as a request
// with its own id: the host method, its params, and the plugin calling.
type hostCall struct {
	Plugin string          `json:"plugin"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Access HostAccess      `json:"access"`
}

// HostAccess is what the plugin call making a ctx.host request may do, as the
// SDK's runtime tracks it: a read reaches only the host methods that read, and
// Confirmed is the user's yes to that call. A workflow's request carries none.
type HostAccess struct {
	ReadOnly  bool `json:"readOnly"`
	Confirmed bool `json:"confirmed"`
	// Device is the one whose tap started the call, as the host sent it.
	Device string `json:"device,omitempty"`
}

// push is a subscription's news as the server sends it: a query's new answer,
// or a stream's new items and its end.
type push struct {
	Subscription string          `json:"subscription"`
	Result       json.RawMessage `json:"result"`
	Items        json.RawMessage `json:"items"`
	Done         bool            `json:"done"`
	Error        *wireError      `json:"error"`
}

// Notice is a plugin's alert for the phones: which plugin sent it, from which
// project, what it says, and the page a tap opens.
type Notice struct {
	Plugin   string `json:"plugin"`
	Root     string `json:"root"`
	Title    string `json:"title"`
	Body     string `json:"body"`
	Page     string `json:"page"`
	Collapse string `json:"collapse"`
	URL      string `json:"url"`
	// Priority "high" breaks through Focus; anything else is a normal alert.
	Priority string `json:"priority"`
}

// server is one running plugins server and the connection to it.
type server struct {
	conn net.Conn
	// stdin is held open: the server exits when it closes, so it never
	// outlives the host.
	stdin io.Closer
	log   *slog.Logger

	writeMu sync.Mutex
	mu      sync.Mutex
	pending map[int]chan reply
	nextID  int
	gone    chan struct{}
}

// startServer runs the plugins server (runtime's `serve`) under ctx and connects
// to it. onPush gets every subscription answer; onGone runs once when it ends.
func startServer(ctx context.Context, bun, runtime, socket, dataDir string, log *slog.Logger, onPush func(push), onNotice func(Notice), onLog func(logPush), onHost func(hostCall) (json.RawMessage, *wireError), onGone func(*server)) (*server, error) {
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, bun, runtime, "serve")
	cmd.Dir = filepath.Dir(runtime)
	cmd.Env = append(os.Environ(),
		"REPOGO_PLUGINS_SOCKET="+socket,
		"REPOGO_DATA_DIR="+dataDir,
		"REPOGO_PLUGINS_PARENT=stdin",
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	logs := &logLines{log: log}
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("plugins: start the plugins server: %w", err)
	}
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()

	conn, err := dialWhenUp(ctx, socket, exited)
	if err != nil {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		return nil, err
	}
	s := &server{conn: conn, stdin: stdin, log: log, pending: map[int]chan reply{}, gone: make(chan struct{})}
	go s.read(onPush, onNotice, onLog, onHost, onGone)
	return s, nil
}

// dialWhenUp waits for the server's socket; it appears once the server listens.
func dialWhenUp(ctx context.Context, socket string, exited <-chan struct{}) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, startTimeout)
	defer cancel()
	tick := time.NewTicker(dialEvery)
	defer tick.Stop()
	for {
		if conn, err := (&net.Dialer{}).DialContext(ctx, "unix", socket); err == nil {
			return conn, nil
		}
		select {
		case <-exited:
			return nil, errors.New("plugins: the plugins server exited while starting; see the host log")
		case <-ctx.Done():
			return nil, fmt.Errorf("plugins: the plugins server did not listen within %s", startTimeout)
		case <-tick.C:
		}
	}
}

func (s *server) read(onPush func(push), onNotice func(Notice), onLog func(logPush), onHost func(hostCall) (json.RawMessage, *wireError), onGone func(*server)) {
	scanner := bufio.NewScanner(s.conn)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		var l line
		if err := json.Unmarshal(scanner.Bytes(), &l); err != nil {
			s.log.Warn("plugins: unreadable line from the plugins server", "err", err)
			continue
		}
		if l.Method == "data" {
			var p push
			if err := json.Unmarshal(l.Params, &p); err == nil {
				onPush(p)
			}
			continue
		}
		if l.Method == "notify" {
			var n Notice
			if err := json.Unmarshal(l.Params, &n); err == nil {
				onNotice(n)
			}
			continue
		}
		if l.Method == "log" {
			var p logPush
			if err := json.Unmarshal(l.Params, &p); err == nil {
				onLog(p)
			}
			continue
		}
		if l.Method == "host" && l.ID != nil {
			go s.answerHost(*l.ID, l.Params, onHost)
			continue
		}
		if l.ID == nil {
			continue
		}
		s.mu.Lock()
		ch := s.pending[*l.ID]
		delete(s.pending, *l.ID)
		s.mu.Unlock()
		if ch != nil {
			ch <- reply{result: l.Result, err: l.Error}
		}
	}
	s.close()
	onGone(s)
}

// request sends one request and waits for its reply. The error is the
// connection's; a plugin's own failure comes back as the wireError.
func (s *server) request(ctx context.Context, method string, params any) (json.RawMessage, *wireError, error) {
	return s.exchange(ctx, method, params, false)
}

// callHeld is a call for an HTTP caller who may leave. When ctx ends first the
// call's ctx.signal aborts, and callHeld still returns only once the plugin
// answers, so whatever the caller holds stays held while that work runs.
func (s *server) callHeld(ctx context.Context, params callParams) (json.RawMessage, *wireError, error) {
	return s.exchange(ctx, "call", params, true)
}

func (s *server) exchange(ctx context.Context, method string, params any, hold bool) (json.RawMessage, *wireError, error) {
	ch := make(chan reply, 1)
	s.mu.Lock()
	s.nextID++
	id := s.nextID
	s.pending[id] = ch
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
	}()

	if err := s.write(id, method, params); err != nil {
		return nil, nil, err
	}
	select {
	case r := <-ch:
		return r.result, r.err, nil
	case <-s.gone:
		return nil, nil, errServerGone
	case <-ctx.Done():
		if !hold {
			return nil, nil, ctx.Err()
		}
	}
	s.mu.Lock()
	s.nextID++
	cancelID := s.nextID
	s.mu.Unlock()
	// Its reply has no waiter and is dropped; the call's own reply ends the wait.
	if err := s.write(cancelID, "cancel", map[string]int{"call": id}); err != nil {
		return nil, nil, err
	}
	select {
	case <-ch:
	case <-s.gone:
	}
	return nil, nil, ctx.Err()
}

// write sends one line under id.
func (s *server) write(id int, method string, params any) error {
	b, err := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	if err != nil {
		return err
	}
	s.writeMu.Lock()
	_, err = s.conn.Write(append(b, '\n'))
	s.writeMu.Unlock()
	if err != nil {
		return errServerGone
	}
	return nil
}

// answerHost runs a plugin's ctx.host off the read loop, so a slow host method
// holds up no other reply, and writes the answer under the server's id.
func (s *server) answerHost(id int, params json.RawMessage, onHost func(hostCall) (json.RawMessage, *wireError)) {
	var call hostCall
	var answer map[string]any
	if err := json.Unmarshal(params, &call); err != nil {
		answer = map[string]any{"id": id, "error": &wireError{Code: "VALIDATION", Message: "plugins: unreadable host call"}}
	} else if result, failure := onHost(call); failure != nil {
		answer = map[string]any{"id": id, "error": failure}
	} else {
		answer = map[string]any{"id": id, "result": result}
	}
	b, err := json.Marshal(answer)
	if err != nil {
		s.log.Warn("plugins: encoding a host answer failed", "err", err)
		return
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if _, err := s.conn.Write(append(b, '\n')); err != nil {
		s.log.Debug("plugins: host answer not delivered", "err", err)
	}
}

func (s *server) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.gone:
		return
	default:
		close(s.gone)
	}
	_ = s.conn.Close()
	_ = s.stdin.Close()
}

// logLines passes the server's own output to the host log a line at a time;
// the plugins' console lines come as `log` pushes instead.
type logLines struct {
	log *slog.Logger
	mu  sync.Mutex
	buf []byte
}

func (l *logLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf = append(l.buf, p...)
	for {
		i := bytes.IndexByte(l.buf, '\n')
		if i < 0 {
			break
		}
		if text := string(l.buf[:i]); text != "" {
			l.log.Info("plugins server", "line", text)
		}
		l.buf = l.buf[i+1:]
	}
	return len(p), nil
}
