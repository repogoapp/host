// Package plugins runs the plugins in the environment's own folder
// (`~/.repogo/plugins/<name>/app.ts`) for every project, through one plugins
// server, and keeps the devices' subscriptions to their queries.
//
// A project never ships plugin code: opening or cloning a repo must not make
// the host run anything. Its pages don't load either: the app takes .ui and
// .html pages only from the environment's plugins, which call a plugin with
// the project they're called from passed along.
package plugins

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/git"
	"github.com/repogoapp/host/internal/outcome"
	"github.com/repogoapp/host/internal/redact"
	"github.com/repogoapp/host/internal/uploads"
)

var (
	// ErrOff is a host without a plugins runtime: a dev build started without
	// REPOGO_PLUGINS_SDK.
	ErrOff = errkind.New(errkind.Unavailable, "plugins: this host was built without the plugins runtime")
	// ErrNoPlugins is an environment without a plugins folder.
	ErrNoPlugins = errkind.New(errkind.NotFound, "plugins: this environment has no plugins (~/.repogo/plugins)")
	// ErrNotYours is a subscription another device made, or one that ended.
	ErrNotYours = errkind.New(errkind.NotFound, "plugins: no such subscription")
)

// The longest a crashed server waits before it is started again.
const maxRestartWait = 30 * time.Second

type Config struct {
	// Runtime is the plugins server's entry: the SDK's src/run.ts on a dev host,
	// the unpacked bundle (Unpack) on a release; empty leaves plugins off.
	Runtime string
	// Bun is the host's own Bun that plugins run on; nil runs them on the
	// user's.
	Bun *Bun
	// Socket is where the plugins server listens; DataDir holds the plugins'
	// data, one folder per namespace a plugin names.
	Socket  string
	DataDir string
	// Global is the environment's plugins folder, the only one run, for every
	// project; empty leaves plugins off.
	Global string
	// Crons is the user's file of schedules, ~/.repogo/crons.json: what runs
	// with no one calling. Empty runs nothing on a schedule.
	Crons string
	// LogsPath is the SQLite file keeping the plugins' console lines; empty keeps none.
	LogsPath string
	// Redact masks the host's secrets in those lines, and learns the plugin keys.
	Redact *redact.Vault
	// Events hears that plugins wrote lines, so every phone's cards showing them
	// reload, and each subscription's new answer, for the device that made it.
	Events emit.Sink
	// Notify pushes a plugin's alert to the phones; nil drops it.
	Notify func(Notice)
	// Keys keeps each plugin's key for its HTTP methods that take one.
	Keys KeyStore
	// KeyChanged pushes the phones that a plugin's key was made or deleted;
	// nil tells no one.
	KeyChanged func(KeyChange)
	// HostID names the public address, h-<host id>; DevicePort is the device
	// address's port, zero when it isn't served.
	HostID     func() string
	DevicePort int
	// PublicOn is whether the public address serves plugins now; nil never does.
	PublicOn func() bool
	// Host runs a host method for a plugin's ctx.host, under what the calling
	// method may do; nil refuses them.
	Host func(ctx context.Context, plugin, method string, params json.RawMessage, access HostAccess) (json.RawMessage, error)
	Log  *slog.Logger
}

type Service struct {
	cfg Config
	// ctx is the host's: the plugins server runs under it, not under a request.
	ctx context.Context

	// startMu makes starting the server one caller's job.
	startMu sync.Mutex
	// cronMu makes reconciling one pass at a time, from reading the file to the
	// last reply: two passes interleaved could each undo the other's schedules.
	cronMu sync.Mutex

	mu       sync.Mutex
	server   *server
	restarts int
	subs     map[string]*subscription
	// prints is each checkout's plugins as last loaded, to reload on a change.
	prints map[string]string
	// crons is crons.json's entries as of the last reconcile, and cronsHeld
	// whether the folder may still run schedules, to clear when the file names none.
	crons     []Cron
	cronsHeld bool
	// logs is the plugins' console lines; nil when the host keeps none.
	logs *Logs
}

// subscription is one device's subscription, by the id the device picked. The
// server knows it as serverID(device, id), so devices can't collide, and the
// device can end it even when its subscribe reply never reached it.
type subscription struct {
	device   device.ID
	id       string
	target   Target
	name     string
	input    json.RawMessage
	revision int
}

func serverID(d device.ID, id string) string { return string(d) + "/" + id }

// subscriptionID is a device's own name for a subscription: short, and plain.
var subscriptionID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func New(ctx context.Context, cfg Config) *Service {
	s := &Service{
		cfg: cfg, ctx: ctx,
		subs: map[string]*subscription{}, prints: map[string]string{},
	}
	if cfg.LogsPath != "" {
		logs, err := OpenLogs(ctx, cfg.LogsPath, defaultLogLimits, cfg.Redact, cfg.Log, s.logged)
		if err != nil {
			// Plugins run without their log sooner than not at all.
			cfg.Log.Warn("plugins: the log is off", "err", err)
		}
		s.logs = logs
	}
	return s
}

// Close writes what the log still holds.
func (s *Service) Close() {
	if s.logs != nil {
		s.logs.Close()
	}
}

// Logs answers the plugins' console lines, newest first.
func (s *Service) Logs(ctx context.Context, q LogQuery) ([]LogLine, error) {
	if s.logs == nil {
		return nil, errkind.ErrUnavailable.Errorf("plugins: this host keeps no plugin log")
	}
	return s.logs.Query(ctx, q)
}

// logged passes a written batch on to the phones.
func (s *Service) logged(plugins []string) {
	s.cfg.Events.All(Logged{Plugins: plugins})
}

// On reports whether this host runs plugins.
func (s *Service) On() bool { return s.cfg.Runtime != "" }

// Has reports whether the environment has plugins this host would run.
func (s *Service) Has() bool {
	_, err := s.folder()
	return err == nil
}

// Target is what the plugins server needs: the plugins folder to run, and the
// caller's folder. The SDK reads home as no project.
type Target struct {
	Dir  string `json:"dir"`
	Root string `json:"root,omitempty"`
}

// folder is the environment's plugins folder, when this host runs plugins and
// the folder exists.
func (s *Service) folder() (Target, error) {
	if !s.On() {
		return Target{}, ErrOff
	}
	if !isDir(s.cfg.Global) {
		return Target{}, ErrNoPlugins
	}
	return Target{Dir: s.cfg.Global}, nil
}

// target is the environment's folder run for path's project. A project's own
// .repogo/plugins is never loaded, so nothing in a repo runs.
func (s *Service) target(path string) (Target, error) {
	if !filepath.IsAbs(path) {
		return Target{}, errkind.ErrInvalid.Errorf("plugins: path must be an absolute path")
	}
	t, err := s.folder()
	if err != nil {
		return Target{}, err
	}
	t.Root = checkout(path)
	return t, nil
}

// Dir is the folder of an environment plugin. It needs no runtime: it is for
// writing the plugin's files, not calling it.
func (s *Service) Dir(plugin string) (string, error) {
	if plugin == "" || plugin != filepath.Base(plugin) || strings.HasPrefix(plugin, ".") {
		return "", errkind.ErrInvalid.Errorf("plugins: %q is not a plugin name", plugin)
	}
	if s.cfg.Global != "" {
		if _, err := os.Stat(filepath.Join(s.cfg.Global, plugin, "app.ts")); err == nil {
			return filepath.Join(s.cfg.Global, plugin), nil
		}
	}
	return "", errkind.ErrNotFound.Errorf("no plugin %q here", plugin)
}

func isDir(path string) bool {
	info, err := os.Stat(path)
	return path != "" && err == nil && info.IsDir()
}

// Caller is who asked for a call, the plugin's ctx.caller.
type Caller string

const (
	CallerCard  Caller = "card"
	CallerAgent Caller = "agent"
)

// Origin is who asked for a call, and for an agent the chat it calls from,
// which its log lines carry.
type Origin struct {
	Caller Caller
	Chat   string
	// Device is the one whose tap this is; the call's own questions go to
	// it alone. Empty when no device tapped: an agent, a schedule.
	Device string
}

// recentErrors is each plugin's error lines in the last hour, for the `plugins` tool's list.
func (s *Service) recentErrors(ctx context.Context) map[string]int {
	if s.logs == nil {
		return nil
	}
	counts, err := s.logs.Errors(ctx, time.Now().Add(-time.Hour).UnixMilli())
	if err != nil {
		s.cfg.Log.Debug("plugins: counting errors failed", "err", err)
	}
	return counts
}

// Call runs one method, a query or a mutation, with files the phone uploaded
// as its input's files. A method with a confirm answers CONFIRM instead of
// running until confirmed says the user agreed.
func (s *Service) Call(ctx context.Context, path, name string, input json.RawMessage, files []uploads.File, confirmed bool, by Origin) (outcome.Answer, error) {
	t, err := s.target(path)
	if err != nil {
		return outcome.Answer{}, err
	}
	return s.ask(ctx, t, "call", callParams{
		Target: t, Name: name, Input: orEmpty(input), Files: files, Confirmed: confirmed, Caller: by.Caller, Chat: by.Chat, Device: by.Device,
	})
}

// CallAskingWrites is Call for a caller that wants the user asked before
// anything that isn't a read: the phone's voice agent, whose model must never
// be the one to say yes. Unconfirmed, a method that isn't a read answers
// CONFIRM: its own question when it has an approve, else one naming it.
func (s *Service) CallAskingWrites(ctx context.Context, path, name string, input json.RawMessage, files []uploads.File, confirmed bool, by Origin) (outcome.Answer, error) {
	if !confirmed {
		m, found, err := s.Method(ctx, path, name)
		if err != nil {
			return outcome.Answer{}, err
		}
		if question, asks := writeQuestion(m, found, name); asks {
			return outcome.Answer{Error: &outcome.Failure{Code: "CONFIRM", Message: question}}, nil
		}
	}
	return s.Call(ctx, path, name, input, files, confirmed, by)
}

// writeQuestion is what to ask before a method that isn't a read and has no
// approve; one with an approve asks its own question when called unconfirmed,
// filled from the input. A method no plugin has is left for Call to refuse.
func writeQuestion(m Asking, found bool, name string) (string, bool) {
	if !found || m.Effect == "read" || m.Approve != "" {
		return "", false
	}
	plugin, method, _ := strings.Cut(name, ".")
	return fmt.Sprintf("Run %s on %s?", method, plugin), true
}

// Subscribe keeps a device's query or stream under the device's id, replacing
// one already there; a query's changed answer, or a stream's batch of items,
// sends plugins.data. A plugin's error on the first run subscribes nothing.
func (s *Service) Subscribe(ctx context.Context, d device.ID, path, name, id string, input json.RawMessage) (Subscribed, error) {
	if !subscriptionID.MatchString(id) {
		return Subscribed{}, errkind.ErrInvalid.Errorf("plugins: a subscription id is 1 to 64 letters, digits, - or _")
	}
	t, err := s.target(path)
	if err != nil {
		return Subscribed{}, err
	}
	srv, err := s.ready(ctx, t)
	if err != nil {
		return Subscribed{}, err
	}
	input = orEmpty(input)
	key := serverID(d, id)
	record := &subscription{device: d, id: id, target: t, name: name, input: input, revision: 1}
	s.mu.Lock()
	s.subs[key] = record
	s.mu.Unlock()

	result, pluginErr, err := srv.request(ctx, "subscribe", subscribeParams{callParams{Target: t, Name: name, Input: input}, key})
	if err != nil || pluginErr != nil {
		s.mu.Lock()
		if s.subs[key] == record {
			delete(s.subs, key)
		}
		s.mu.Unlock()
	}
	if err != nil {
		// The request may have reached the server: end it there too.
		_, _, _ = srv.request(s.ctx, "unsubscribe", map[string]string{"subscription": key})
		return Subscribed{}, err
	}
	if pluginErr != nil {
		return Subscribed{Error: pluginErr.toError()}, nil
	}
	var first struct {
		Result json.RawMessage `json:"result"`
		Stream bool            `json:"stream"`
	}
	if err := json.Unmarshal(result, &first); err != nil {
		return Subscribed{}, fmt.Errorf("plugins: unreadable subscribe reply: %w", err)
	}
	return Subscribed{Subscription: id, Revision: 1, Result: first.Result, Stream: first.Stream}, nil
}

// Unsubscribe ends one of a device's subscriptions.
func (s *Service) Unsubscribe(ctx context.Context, d device.ID, id string) error {
	key := serverID(d, id)
	s.mu.Lock()
	if _, ok := s.subs[key]; !ok {
		s.mu.Unlock()
		return ErrNotYours
	}
	delete(s.subs, key)
	srv := s.server
	s.mu.Unlock()
	if srv != nil {
		_, _, _ = srv.request(ctx, "unsubscribe", map[string]string{"subscription": key})
	}
	return nil
}

// Leave ends every subscription a device holds: it disconnected, and
// subscribes again when it comes back.
func (s *Service) Leave(d device.ID) {
	s.mu.Lock()
	var ended []string
	for id, sub := range s.subs {
		if sub.device == d {
			ended = append(ended, id)
			delete(s.subs, id)
		}
	}
	srv := s.server
	s.mu.Unlock()
	if srv == nil {
		return
	}
	for _, id := range ended {
		_, _, _ = srv.request(s.ctx, "unsubscribe", map[string]string{"subscription": id})
	}
}

// FilesChanged reloads the environment's plugins when their code moved, so
// subscriptions show what the edited code answers. A project's folders are
// never loaded, so their changes reload nothing.
func (s *Service) FilesChanged(path string, files []string) {
	if path != s.cfg.Global || !isDir(path) {
		return
	}
	for _, f := range files {
		if !strings.Contains("/"+f, "/node_modules/") {
			s.reload(s.ctx, Target{Dir: s.cfg.Global})
			return
		}
	}
}

type callParams struct {
	Target
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	Files     []uploads.File  `json:"files,omitempty"`
	Confirmed bool            `json:"confirmed,omitempty"`
	Caller    Caller          `json:"caller,omitempty"`
	Chat      string          `json:"chat,omitempty"`
	Device    string          `json:"device,omitempty"`
}

type subscribeParams struct {
	callParams
	Subscription string `json:"subscription"`
}

func (s *Service) ask(ctx context.Context, t Target, method string, params any) (outcome.Answer, error) {
	return s.answer(ctx, t, func(srv *server) (json.RawMessage, *wireError, error) { return srv.request(ctx, method, params) })
}

// askHeld runs a call for an HTTP caller, who may leave: see server.callHeld.
func (s *Service) askHeld(ctx context.Context, t Target, params callParams) (outcome.Answer, error) {
	return s.answer(ctx, t, func(srv *server) (json.RawMessage, *wireError, error) { return srv.callHeld(ctx, params) })
}

func (s *Service) answer(ctx context.Context, t Target, send func(*server) (json.RawMessage, *wireError, error)) (outcome.Answer, error) {
	srv, err := s.ready(ctx, t)
	if err != nil {
		return outcome.Answer{}, err
	}
	result, pluginErr, err := send(srv)
	if err != nil {
		return outcome.Answer{}, err
	}
	if pluginErr != nil {
		return outcome.Answer{Error: pluginErr.toError()}, nil
	}
	return outcome.Answer{Result: result}, nil
}

// ready is the running server, started if need be, with t's plugins current: an
// agent that edits a plugin and calls it in the next breath gets the new code.
func (s *Service) ready(ctx context.Context, t Target) (*server, error) {
	srv, err := s.running(ctx)
	if err != nil {
		return nil, err
	}
	current := fingerprint(t.Dir)
	s.mu.Lock()
	last, seen := s.prints[t.Dir]
	s.prints[t.Dir] = current
	s.mu.Unlock()
	if seen && last != current {
		if _, _, err := srv.request(ctx, "reload", t); err != nil {
			return nil, err
		}
	}
	return srv, nil
}

func (s *Service) reload(ctx context.Context, t Target) {
	s.mu.Lock()
	srv := s.server
	s.prints[t.Dir] = fingerprint(t.Dir)
	s.mu.Unlock()
	if srv == nil {
		return
	}
	if _, _, err := srv.request(ctx, "reload", t); err != nil {
		s.cfg.Log.Warn("plugins: reload failed", "dir", t.Dir, "err", err)
	}
}

func (s *Service) running(ctx context.Context) (*server, error) {
	s.mu.Lock()
	srv := s.server
	s.mu.Unlock()
	if srv != nil {
		return srv, nil
	}
	s.startMu.Lock()
	defer s.startMu.Unlock()
	s.mu.Lock()
	srv = s.server
	s.mu.Unlock()
	if srv != nil {
		return srv, nil
	}
	bun, err := s.cfg.Bun.Path(ctx)
	if err != nil {
		return nil, errkind.ErrUnavailable.Errorf("plugins: no Bun to run plugins on (%v); install Bun (bun.sh) on this environment", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	srv, err = startServer(s.ctx, bun, s.cfg.Runtime, s.cfg.Socket, s.cfg.DataDir, s.cfg.Log, s.pushed, s.notified, s.wrote, s.hosted, s.lost)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.server = srv
	// Code is loaded afresh by the new server.
	clear(s.prints)
	s.mu.Unlock()
	s.cfg.Log.Info("plugins: server started", "socket", s.cfg.Socket)
	return srv, nil
}

// pushed passes a subscription's news to its device.
func (s *Service) pushed(p push) {
	s.mu.Lock()
	sub, ok := s.subs[p.Subscription]
	if !ok {
		s.mu.Unlock()
		return
	}
	sub.revision++
	data := Data{Subscription: sub.id, Revision: sub.revision, Result: p.Result, Items: p.Items, Done: p.Done, Error: p.Error.toError()}
	d := sub.device
	s.mu.Unlock()
	if err := s.cfg.Events.To(d, data); err != nil {
		s.cfg.Log.Debug("plugins: data push failed", "device", d, "err", err)
	}
}

// wrote keeps a folder's console lines; a host without a log drops them.
func (s *Service) wrote(p logPush) {
	if s.logs != nil {
		s.logs.Add(p.Dir, p.Records)
	}
}

// notified passes a plugin's alert on to the phones.
func (s *Service) notified(n Notice) {
	if s.cfg.Notify == nil || n.Title == "" {
		return
	}
	s.cfg.Notify(n)
}

// hosted runs a plugin's ctx.host under the host's context, its failure
// carried back in the SDK's own codes.
func (s *Service) hosted(call hostCall) (json.RawMessage, *wireError) {
	if s.cfg.Host == nil {
		return nil, &wireError{Code: "INTERNAL", Message: "plugins: this host runs no host methods for plugins"}
	}
	params := call.Params
	if len(params) == 0 || string(params) == "null" {
		params = json.RawMessage("{}")
	}
	result, err := s.cfg.Host(s.ctx, call.Plugin, call.Method, params, call.Access)
	if err != nil {
		return nil, &wireError{Code: sdkCode(err), Message: err.Error()}
	}
	return result, nil
}

// sdkCode is an error's kind as the SDK names it.
func sdkCode(err error) string {
	switch errkind.Of(err) {
	case errkind.Invalid:
		return "VALIDATION"
	case errkind.NotFound:
		return "NOT_FOUND"
	case errkind.Denied:
		return "FORBIDDEN"
	}
	return "INTERNAL"
}

// lost is the server's connection ending. Subscriptions are taken up again on
// a new server, after a wait that grows with each crash in a row.
func (s *Service) lost(srv *server) {
	s.mu.Lock()
	if s.server != srv {
		s.mu.Unlock()
		return
	}
	s.server = nil
	s.restarts++
	wait := min(time.Duration(s.restarts)*time.Second, maxRestartWait)
	held := len(s.subs) > 0 || s.hasWorkflows()
	s.mu.Unlock()
	s.cfg.Log.Warn("plugins: server stopped", "subscriptions", held)
	if !held || s.ctx.Err() != nil {
		return
	}
	go func() {
		select {
		case <-s.ctx.Done():
			return
		case <-time.After(wait):
		}
		s.resubscribe()
	}()
}

// resubscribe takes every subscription up on a new server, under the same
// ids, and sends each device its answer as a push: a stream's is empty, so
// the device drops what it held as the stream starts over.
func (s *Service) resubscribe() {
	srv, err := s.running(s.ctx)
	if err != nil {
		s.cfg.Log.Warn("plugins: restart failed", "err", err)
		return
	}
	s.mu.Lock()
	s.restarts = 0
	subs := map[string]subscription{}
	for id, sub := range s.subs {
		subs[id] = *sub
	}
	s.mu.Unlock()
	for id, sub := range subs {
		params := subscribeParams{callParams{Target: sub.target, Name: sub.name, Input: sub.input}, id}
		result, pluginErr, err := srv.request(s.ctx, "subscribe", params)
		if err != nil {
			return
		}
		data := Data{Subscription: sub.id, Error: pluginErr.toError()}
		if pluginErr == nil {
			var first struct {
				Result json.RawMessage `json:"result"`
			}
			_ = json.Unmarshal(result, &first)
			data.Result = first.Result
		}
		s.mu.Lock()
		live, ok := s.subs[id]
		if ok {
			live.revision++
			data.Revision = live.revision
		}
		s.mu.Unlock()
		if ok {
			_ = s.cfg.Events.To(sub.device, data)
		}
	}
}

func orEmpty(input json.RawMessage) json.RawMessage {
	if len(input) == 0 || string(input) == "null" {
		return json.RawMessage("{}")
	}
	return input
}

// checkout is the git checkout a folder is in, a linked worktree included, so
// an agent can change a plugin on a branch without touching main's.
func checkout(path string) string {
	if root := git.Root(path); root != "" {
		return root
	}
	return filepath.Clean(path)
}

// fingerprint is the plugins' source as of now: each file's path, size and time.
func fingerprint(dir string) string {
	h := sha256.New()
	_ = filepath.WalkDir(dir, func(path string, e fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if e.IsDir() && e.Name() == "node_modules" {
			return filepath.SkipDir
		}
		if info, err := e.Info(); err == nil && !e.IsDir() {
			fmt.Fprintf(h, "%s %d %d\n", path, info.Size(), info.ModTime().UnixNano())
		}
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))
}

// bunPath finds Bun on PATH, then where its installer puts it: a host started
// at login may not have the shell's PATH.
func bunPath() (string, error) {
	if path, err := exec.LookPath("bun"); err == nil {
		return path, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	// LookPath on a path adds Windows' .exe and checks it can run.
	path, err := exec.LookPath(filepath.Join(home, ".bun", "bin", "bun"))
	if err != nil {
		return "", errors.New("bun not found")
	}
	return path, nil
}
