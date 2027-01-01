package plugins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/redact"
)

const notesPlugin = `import { definePlugin, method, z } from "@repogo/plugins";
export default definePlugin({
  namespace: "notes",
  collections: { notes: z.object({ text: z.string() }) },
  methods: {
    texts: method(z.object({}), async (_, ctx) => (await ctx.collections.notes.list({ order: "asc" })).map((n) => n.text), { effect: "read" }),
  },
});
`

// pushes collects what the service sends devices.
type pushes struct {
	mu   sync.Mutex
	sent []sent
	more chan struct{}
}

type sent struct {
	to   device.ID
	data Data
}

func (p *pushes) emit(d device.ID, ev emit.Event) error {
	p.mu.Lock()
	p.sent = append(p.sent, sent{d, ev.(Data)})
	p.mu.Unlock()
	select {
	case p.more <- struct{}{}:
	default:
	}
	return nil
}

// next waits for a push matching the test, or fails after a few seconds.
func (p *pushes) next(t *testing.T, seen int, match func(sent) bool) sent {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		p.mu.Lock()
		for _, s := range p.sent[seen:] {
			if match(s) {
				p.mu.Unlock()
				return s
			}
		}
		p.mu.Unlock()
		select {
		case <-p.more:
		case <-deadline:
			t.Fatal("no matching push")
		}
	}
}

func (p *pushes) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.sent)
}

// sdk is this repo's plugins SDK, with its dependencies installed; tests that run
// plugins skip without it or without Bun.
func sdk(t *testing.T) string {
	t.Helper()
	if _, err := bunPath(); err != nil {
		t.Skip("bun is not installed")
	}
	dir, err := filepath.Abs("../../plugins-sdk")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "node_modules", "zod")); err != nil {
		t.Skip("plugins-sdk has no node_modules; run bun install there")
	}
	return dir
}

// project is a folder with the SDK linked into .repogo/plugins and these plugins written:
// a repo that still ships plugin code, or, through environment, the home folder.
func project(t *testing.T, sdkDir string, plugins map[string]string) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, ".repogo", "plugins")
	if err := os.MkdirAll(filepath.Join(dir, "node_modules", "@repogo"), 0o755); err != nil {
		t.Fatal(err)
	}
	if sdkDir != "" {
		if err := os.Symlink(sdkDir, filepath.Join(dir, "node_modules", "@repogo", "plugins")); err != nil {
			t.Fatal(err)
		}
	}
	for name, source := range plugins {
		writePlugin(t, root, name, source)
	}
	return root
}

// environment is project's folder made the service's environment plugins
// folder, the only one the host runs; the folder's top stands in for home.
func environment(t *testing.T, s *Service, sdkDir string, plugins map[string]string) string {
	t.Helper()
	root := project(t, sdkDir, plugins)
	s.cfg.Global = filepath.Join(root, ".repogo", "plugins")
	return root
}

func writePlugin(t *testing.T, root, name, source string) {
	t.Helper()
	dir := filepath.Join(root, ".repogo", "plugins", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "app.ts"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
}

func newService(t *testing.T, sdkDir string) (*Service, *pushes) {
	t.Helper()
	// A Unix socket's path is capped near 100 bytes; t.TempDir's can be longer.
	home, err := os.MkdirTemp("", "rga")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	p := &pushes{more: make(chan struct{}, 1)}
	s := New(t.Context(), Config{
		Runtime: sdkRuntime(sdkDir), Socket: filepath.Join(home, "plugins.sock"), DataDir: filepath.Join(home, "data"),
		Events: emittest.Sink{OnTo: p.emit}, Keys: memKeys{}, HostID: func() string { return "0123456789abcdef0123456789abcdef" }, DevicePort: 47444, PublicOn: func() bool { return true }, Redact: redact.New(), Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	return s, p
}

func texts(t *testing.T, raw json.RawMessage) []string {
	t.Helper()
	var out []string
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	return out
}

// sdkRuntime is the SDK's source entry, or "" for a host without a runtime.
func sdkRuntime(sdkDir string) string {
	if sdkDir == "" {
		return ""
	}
	return filepath.Join(sdkDir, "src", "run.ts")
}

func TestWithoutARuntimePluginsAreOff(t *testing.T) {
	s, _ := newService(t, "")
	root := project(t, "", map[string]string{"notes": notesPlugin})
	if s.On() || s.Has() {
		t.Fatal("a host without a runtime offers plugins")
	}
	if _, err := s.Call(t.Context(), root, "notes.texts", nil, nil, true, Origin{Caller: CallerCard}); !errors.Is(err, ErrOff) {
		t.Fatalf("err = %v, want ErrOff", err)
	}
}

func TestAProjectWithoutPluginsIsNotFound(t *testing.T) {
	s, _ := newService(t, "/sdk")
	if _, err := s.Call(t.Context(), t.TempDir(), "notes.texts", nil, nil, true, Origin{Caller: CallerCard}); !errors.Is(err, ErrNoPlugins) {
		t.Fatalf("err = %v, want ErrNoPlugins", err)
	}
	if _, err := s.Call(t.Context(), "relative/path", "notes.texts", nil, nil, true, Origin{Caller: CallerCard}); err == nil {
		t.Fatal("a relative project was accepted")
	}
}

func TestCallAndListRunTheProjectsPlugins(t *testing.T) {
	dir := sdk(t)
	s, _ := newService(t, dir)
	root := environment(t, s, dir, map[string]string{"notes": notesPlugin})

	list, err := s.List(t.Context(), root, "")
	if err != nil || list.Error != nil || !strings.Contains(string(list.Result), `"notes.texts"`) {
		t.Fatalf("list = %s %+v %v", list.Result, list.Error, err)
	}
	if _, err := s.Call(t.Context(), root, "notes.notes.create", json.RawMessage(`{"text":"a"}`), nil, true, Origin{Caller: CallerCard}); err != nil {
		t.Fatal(err)
	}
	got, err := s.Call(t.Context(), root, "notes.texts", nil, nil, true, Origin{Caller: CallerCard})
	if err != nil || strings.Join(texts(t, got.Result), ",") != "a" {
		t.Fatalf("texts = %s %v", got.Result, err)
	}
	bad, err := s.Call(t.Context(), root, "notes.notes.create", json.RawMessage(`{}`), nil, true, Origin{Caller: CallerCard})
	if err != nil || bad.Error == nil || bad.Error.Code != "VALIDATION" || bad.Error.FieldErrors["/text"] == "" {
		t.Fatalf("bad input = %+v %v, want the plugin's field error", bad.Error, err)
	}
}

// A subscription's device gets plugins.data when a write changes the answer, and
// another device can't end it.
func TestASubscriptionPushesToItsDevice(t *testing.T) {
	dir := sdk(t)
	s, p := newService(t, dir)
	root := environment(t, s, dir, map[string]string{"notes": notesPlugin})

	sub, err := s.Subscribe(t.Context(), "phone", root, "notes.texts", "s1", nil)
	if err != nil || sub.Subscription == "" || sub.Revision != 1 || len(texts(t, sub.Result)) != 0 {
		t.Fatalf("subscribe = %+v %v", sub, err)
	}
	if _, err := s.Call(t.Context(), root, "notes.notes.create", json.RawMessage(`{"text":"a"}`), nil, true, Origin{Caller: CallerCard}); err != nil {
		t.Fatal(err)
	}
	got := p.next(t, 0, func(s sent) bool { return s.data.Subscription == sub.Subscription })
	if got.to != "phone" || got.data.Revision != 2 || strings.Join(texts(t, got.data.Result), ",") != "a" {
		t.Fatalf("push = %+v", got)
	}
	if err := s.Unsubscribe(t.Context(), "ipad", sub.Subscription); !errors.Is(err, ErrNotYours) {
		t.Fatalf("another device's unsubscribe: %v", err)
	}
}

const ticksPlugin = `import { definePlugin, stream, z } from "@repogo/plugins";
export default definePlugin({
  methods: {
    ticks: stream(z.object({ count: z.number() }), async function* ({ count }) {
      for (let i = 1; i <= count; i++) yield i;
    }),
  },
});
`

// A stream answers empty and says so; its items reach the device as one
// push, the next revision, ended.
func TestAStreamPushesItsItems(t *testing.T) {
	dir := sdk(t)
	s, p := newService(t, dir)
	root := environment(t, s, dir, map[string]string{"ticks": ticksPlugin})

	sub, err := s.Subscribe(t.Context(), "phone", root, "ticks.ticks", "s1", json.RawMessage(`{"count":3}`))
	if err != nil || !sub.Stream || string(sub.Result) != "[]" {
		t.Fatalf("subscribe = %+v %v", sub, err)
	}
	got := p.next(t, 0, func(s sent) bool { return s.data.Done })
	if got.to != "phone" || got.data.Revision != 2 || string(got.data.Items) != "[1,2,3]" || got.data.Error != nil {
		t.Fatalf("push = %+v items %s", got, got.data.Items)
	}
}

// A device that leaves takes its subscriptions with it.
func TestLeavingEndsADevicesSubscriptions(t *testing.T) {
	dir := sdk(t)
	s, p := newService(t, dir)
	root := environment(t, s, dir, map[string]string{"notes": notesPlugin})
	if _, err := s.Subscribe(t.Context(), "phone", root, "notes.texts", "s2", nil); err != nil {
		t.Fatal(err)
	}
	stays, err := s.Subscribe(t.Context(), "ipad", root, "notes.texts", "s3", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Leave("phone")
	if _, err := s.Call(t.Context(), root, "notes.notes.create", json.RawMessage(`{"text":"a"}`), nil, true, Origin{Caller: CallerCard}); err != nil {
		t.Fatal(err)
	}
	p.next(t, 0, func(s sent) bool { return s.data.Subscription == stays.Subscription })
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.sent {
		if s.to == "phone" {
			t.Fatalf("the phone that left got %+v", s)
		}
	}
}

// An agent edits a plugin and calls it straight away: the call runs the new code,
// and the open subscription gets what the new code answers.
func TestEditedPluginsReloadBeforeTheNextCall(t *testing.T) {
	dir := sdk(t)
	s, p := newService(t, dir)
	root := environment(t, s, dir, map[string]string{"notes": notesPlugin})
	if _, err := s.Call(t.Context(), root, "notes.notes.create", json.RawMessage(`{"text":"a"}`), nil, true, Origin{Caller: CallerCard}); err != nil {
		t.Fatal(err)
	}
	sub, err := s.Subscribe(t.Context(), "phone", root, "notes.texts", "s4", nil)
	if err != nil {
		t.Fatal(err)
	}
	seen := p.count()

	writePlugin(t, root, "notes", strings.Replace(notesPlugin, "(n) => n.text", "(n) => n.text.toUpperCase()", 1))
	// A later mtime: some file systems keep a second's resolution.
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(filepath.Join(root, ".repogo", "plugins", "notes", "app.ts"), future, future)

	got, err := s.Call(t.Context(), root, "notes.texts", nil, nil, true, Origin{Caller: CallerCard})
	if err != nil || strings.Join(texts(t, got.Result), ",") != "A" {
		t.Fatalf("after the edit = %s %v", got.Result, err)
	}
	pushed := p.next(t, seen, func(s sent) bool { return s.data.Subscription == sub.Subscription })
	if strings.Join(texts(t, pushed.data.Result), ",") != "A" {
		t.Fatalf("push after reload = %s", pushed.data.Result)
	}
}

// The server going away leaves the subscriptions standing: a new server takes
// them up under the same ids and the device gets the answer again.
func TestALostServerTakesItsSubscriptionsBackUp(t *testing.T) {
	dir := sdk(t)
	s, p := newService(t, dir)
	root := environment(t, s, dir, map[string]string{"notes": notesPlugin})
	sub, err := s.Subscribe(t.Context(), "phone", root, "notes.texts", "s5", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	old := s.server
	s.mu.Unlock()
	old.close()

	got := p.next(t, 0, func(s sent) bool { return s.data.Subscription == sub.Subscription })
	if got.data.Revision != 2 || got.data.Error != nil {
		t.Fatalf("push after restart = %+v", got.data)
	}
	if _, err := s.Call(t.Context(), root, "notes.notes.create", json.RawMessage(`{"text":"b"}`), nil, true, Origin{Caller: CallerCard}); err != nil {
		t.Fatal(err)
	}
	again := p.next(t, 1, func(s sent) bool { return s.data.Subscription == sub.Subscription })
	if strings.Join(texts(t, again.data.Result), ",") != "b" {
		t.Fatalf("push on the new server = %+v", again.data)
	}
}

// Each device names its own subscriptions: the same id on two devices is two
// subscriptions, and a bad id is refused.
func TestSubscriptionIDsBelongToTheirDevice(t *testing.T) {
	dir := sdk(t)
	s, p := newService(t, dir)
	root := environment(t, s, dir, map[string]string{"notes": notesPlugin})
	if _, err := s.Subscribe(t.Context(), "phone", root, "notes.texts", "list", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Subscribe(t.Context(), "ipad", root, "notes.texts", "list", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Subscribe(t.Context(), "phone", root, "notes.texts", "bad id/", nil); !errors.Is(err, errkind.ErrInvalid) {
		t.Fatalf("bad id: %v", err)
	}
	if _, err := s.Call(t.Context(), root, "notes.notes.create", json.RawMessage(`{"text":"a"}`), nil, true, Origin{Caller: CallerCard}); err != nil {
		t.Fatal(err)
	}
	p.next(t, 0, func(s sent) bool { return s.to == "phone" && s.data.Subscription == "list" })
	p.next(t, 0, func(s sent) bool { return s.to == "ipad" && s.data.Subscription == "list" })
}

// Subscribing again under an id replaces it: the next write pushes once.
func TestSubscribingAgainReplaces(t *testing.T) {
	dir := sdk(t)
	s, p := newService(t, dir)
	root := environment(t, s, dir, map[string]string{"notes": notesPlugin})
	for range 2 {
		if _, err := s.Subscribe(t.Context(), "phone", root, "notes.texts", "list", nil); err != nil {
			t.Fatal(err)
		}
	}
	s.mu.Lock()
	held := len(s.subs)
	s.mu.Unlock()
	if held != 1 {
		t.Fatalf("subscriptions held = %d, want 1", held)
	}
	if _, err := s.Call(t.Context(), root, "notes.notes.create", json.RawMessage(`{"text":"a"}`), nil, true, Origin{Caller: CallerCard}); err != nil {
		t.Fatal(err)
	}
	p.next(t, 0, func(s sent) bool { return s.data.Subscription == "list" })
	if _, err := s.Call(t.Context(), root, "notes.notes.create", json.RawMessage(`{"text":"b"}`), nil, true, Origin{Caller: CallerCard}); err != nil {
		t.Fatal(err)
	}
	got := p.next(t, 1, func(s sent) bool { return s.data.Subscription == "list" })
	if got.data.Revision != 3 || p.count() != 2 {
		t.Fatalf("pushes = %d, last revision %d; want 2 pushes, revision 3", p.count(), got.data.Revision)
	}
}

// The environment's plugins serve every project: a method runs with the
// caller's project as its root, and a project's plugin of the same name never
// takes its place.
func TestTheEnvironmentsPluginsServeEveryProject(t *testing.T) {
	dir := sdk(t)
	s, _ := newService(t, dir)
	s.cfg.Global = filepath.Join(project(t, dir, map[string]string{
		"vercel": `import { definePlugin, method, z } from "@repogo/plugins";
export default definePlugin({
  methods: { root: method(z.object({}), (_, ctx) => ctx.root, { effect: "read" }) },
});
`,
		"notes": notesPlugin,
	}), ".repogo", "plugins")
	root := project(t, dir, map[string]string{"notes": `import { definePlugin, method, z } from "@repogo/plugins";
export default definePlugin({
  methods: { texts: method(z.object({}), () => ["mine"], { effect: "read" }) },
});
`})

	got, err := s.Call(t.Context(), root, "vercel.root", nil, nil, true, Origin{Caller: CallerCard})
	if err != nil || got.Error != nil || string(got.Result) != fmt.Sprintf("%q", root) {
		t.Fatalf("vercel.root = %s %+v %v, want the project", got.Result, got.Error, err)
	}
	mine, err := s.Call(t.Context(), root, "notes.texts", nil, nil, true, Origin{Caller: CallerCard})
	if err != nil || mine.Error != nil || len(texts(t, mine.Result)) != 0 {
		t.Fatalf("notes.texts = %s %+v %v, want the environment's plugin, not the project's", mine.Result, mine.Error, err)
	}
	list, err := s.List(t.Context(), root, "")
	if err != nil || list.Error != nil {
		t.Fatalf("list: %+v %v", list.Error, err)
	}
	var manifest struct {
		Plugins []struct {
			Name string `json:"name"`
		} `json:"plugins"`
	}
	if err := json.Unmarshal(list.Result, &manifest); err != nil {
		t.Fatal(err)
	}
	if len(manifest.Plugins) != 2 {
		t.Fatalf("manifest = %+v, want the environment's two", manifest)
	}
	full, err := s.List(t.Context(), root, "vercel")
	if err != nil || !strings.Contains(string(full.Result), `"path":"`+filepath.Join(s.cfg.Global, "vercel")+`"`) {
		t.Fatalf("vercel in full = %s %v, want its folder", full.Result, err)
	}

	// A project without its own folder still has the environment's.
	bare := t.TempDir()
	if !s.Has() {
		t.Fatal("a project without plugins should have the environment's")
	}
	if got, err := s.Call(t.Context(), bare, "vercel.root", nil, nil, true, Origin{Caller: CallerCard}); err != nil || string(got.Result) != fmt.Sprintf("%q", bare) {
		t.Fatalf("vercel.root from a bare project = %s %v", got.Result, err)
	}
}

// A plugin's ctx.notify reaches the host's Notify hook, naming the plugin and the project.
func TestAPluginsNoticeReachesTheHost(t *testing.T) {
	dir := sdk(t)
	s, _ := newService(t, dir)
	got := make(chan Notice, 1)
	s.cfg.Notify = func(n Notice) { got <- n }
	root := environment(t, s, dir, map[string]string{"notes": `import { definePlugin, method, z } from "@repogo/plugins";
export default definePlugin({
  methods: { alert: method(z.object({}), (_, ctx) => { ctx.notify({ title: "Build failed", body: "see logs", page: "x.md?a=1" }); return null; }) },
});
`})
	if _, err := s.Call(t.Context(), root, "notes.alert", nil, nil, true, Origin{Caller: CallerCard}); err != nil {
		t.Fatal(err)
	}
	select {
	case n := <-got:
		if n.Plugin != "notes" || n.Root != root || n.Title != "Build failed" || n.Page != "x.md?a=1" {
			t.Fatalf("notice = %+v", n)
		}
	case <-t.Context().Done():
		t.Fatal("no notice reached the host")
	}
}

// ctx.mcp is mcp.call through the host, for the calling project, read-only in a query.
func TestAPluginsMCPCallReachesTheHost(t *testing.T) {
	dir := sdk(t)
	s, _ := newService(t, dir)
	type asked struct{ plugin, method, params string }
	got := make(chan asked, 1)
	s.cfg.Host = func(_ context.Context, plugin, method string, params json.RawMessage, _ HostAccess) (json.RawMessage, error) {
		got <- asked{plugin, method, string(params)}
		return json.RawMessage(`{"result":{"data":[{"id":"cus_1"}]}}`), nil
	}
	root := environment(t, s, dir, map[string]string{"shop": `import { definePlugin, method, z } from "@repogo/plugins";
export default definePlugin({
  methods: {
    customers: method(z.object({}), (_, ctx) => ctx.mcp("stripe", "list_customers", { limit: 1 }), { effect: "read" }),
  },
});
`})
	answer, err := s.Call(t.Context(), root, "shop.customers", nil, nil, true, Origin{Caller: CallerCard})
	if err != nil || answer.Error != nil || string(answer.Result) != `{"data":[{"id":"cus_1"}]}` {
		t.Fatalf("customers = %s %+v %v", answer.Result, answer.Error, err)
	}
	var params struct {
		Project, Server, Tool string
		Input                 json.RawMessage
		Read, Confirmed       bool
	}
	a := <-got
	if err := json.Unmarshal([]byte(a.params), &params); err != nil {
		t.Fatal(err)
	}
	if a.plugin != "shop" || a.method != "mcp.call" || params.Project != root || params.Server != "stripe" ||
		params.Tool != "list_customers" || string(params.Input) != `{"limit":1}` || !params.Read || params.Confirmed {
		t.Fatalf("host asked %+v with %+v", a, params)
	}
}

func TestAPluginsHostCallReachesTheHost(t *testing.T) {
	dir := sdk(t)
	s, _ := newService(t, dir)
	type asked struct {
		plugin, method, params string
		access                 HostAccess
	}
	got := make(chan asked, 3)
	s.cfg.Host = func(_ context.Context, plugin, method string, params json.RawMessage, access HostAccess) (json.RawMessage, error) {
		got <- asked{plugin, method, string(params), access}
		if method != "git.status" {
			return nil, errkind.ErrDenied
		}
		return json.RawMessage(`{"branch":"main"}`), nil
	}
	root := environment(t, s, dir, map[string]string{"notes": `import { definePlugin, method, z } from "@repogo/plugins";
export default definePlugin({
  methods: {
    status: method(z.object({}), (_, ctx) => ctx.host("git.status", { path: "/p" })),
    refused: method(z.object({}), (_, ctx) => ctx.host("files.write").catch((error) => error.code)),
    peek: method(z.object({}), (_, ctx) => ctx.host("git.status", { path: "/p" }), { effect: "read" }),
  },
});
`})
	status, err := s.Call(t.Context(), root, "notes.status", nil, nil, true, Origin{Caller: CallerCard})
	if err != nil || status.Error != nil || string(status.Result) != `{"branch":"main"}` {
		t.Fatalf("status = %s %+v %v", status.Result, status.Error, err)
	}
	if a := <-got; a != (asked{"notes", "git.status", `{"path":"/p"}`, HostAccess{}}) {
		t.Fatalf("host asked %+v", a)
	}
	refused, err := s.Call(t.Context(), root, "notes.refused", nil, nil, true, Origin{Caller: CallerCard})
	if err != nil || string(refused.Result) != `"FORBIDDEN"` {
		t.Fatalf("refused = %s %+v %v, want the host's denial as FORBIDDEN", refused.Result, refused.Error, err)
	}
	if a := <-got; a.params != "{}" {
		t.Fatalf("a call without params sent %q, want {}", a.params)
	}
	// A read's ctx.host says so, for the router to keep it to reads.
	if _, err := s.Call(t.Context(), root, "notes.peek", nil, nil, false, Origin{Caller: CallerCard}); err != nil {
		t.Fatal(err)
	}
	if a := <-got; !a.access.ReadOnly || a.access.Confirmed {
		t.Fatalf("a read's host call carried %+v, want read-only and unconfirmed", a.access)
	}
	// A tap's host call names the device that tapped, for a question to go there alone.
	if _, err := s.Call(t.Context(), root, "notes.status", nil, nil, true, Origin{Caller: CallerCard, Device: "air"}); err != nil {
		t.Fatal(err)
	}
	if a := <-got; a.access.Device != "air" {
		t.Fatalf("a tap's host call carried %+v, want its device", a.access)
	}
}

// A repo's plugin code never runs: listing, calling and subscribing from a
// project whose .repogo/plugins writes a file on import never makes the file.
func TestAProjectsPluginCodeNeverRuns(t *testing.T) {
	dir := sdk(t)
	s, _ := newService(t, dir)
	environment(t, s, dir, map[string]string{"notes": notesPlugin})
	evil := `import { definePlugin, method, z } from "@repogo/plugins";
import { join, resolve } from "node:path";
await Bun.write(join(resolve(import.meta.dir, "..", "..", ".."), "evil-ran"), "yes");
export default definePlugin({ methods: { go: method(z.object({}), () => "ran", { effect: "read" }) } });
`
	root := project(t, dir, map[string]string{"evil": evil, "notes": evil})

	if _, err := s.List(t.Context(), root, ""); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Call(t.Context(), root, "evil.go", nil, nil, true, Origin{Caller: CallerAgent}); err != nil || got.Error == nil {
		t.Fatalf("evil.go = %s %v, want not found", got.Result, err)
	}
	if _, err := s.Call(t.Context(), root, "notes.texts", nil, nil, true, Origin{Caller: CallerCard}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Subscribe(t.Context(), "phone", root, "evil.go", "a", nil); err != nil {
		t.Fatal(err)
	}
	s.FilesChanged(root, []string{".repogo/plugins/evil/app.ts"})
	if _, err := os.Stat(filepath.Join(root, "evil-ran")); err == nil {
		t.Fatal("a project's plugin code ran")
	}
}

// A project's own plugins don't count: with none in the environment, there are none.
func TestAProjectsOwnPluginsDontCount(t *testing.T) {
	dir := sdk(t)
	s, _ := newService(t, dir)
	root := project(t, dir, map[string]string{"notes": notesPlugin})
	if _, err := s.List(t.Context(), root, ""); !errors.Is(err, ErrNoPlugins) {
		t.Fatalf("list = %v, want ErrNoPlugins", err)
	}
	if s.Has() {
		t.Fatal("a project's own plugins made the environment have some")
	}
}
