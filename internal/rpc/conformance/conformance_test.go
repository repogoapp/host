// Package conformance checks that a method answers the same however it was
// reached: in process, over the loopback WebSocket, or over the host's pinned TLS
// as phones reach it through the relay.
package conformance_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/forward"
	"github.com/repogoapp/host/internal/handshake"
	"github.com/repogoapp/host/internal/hostclient"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/rpc/registry"
	"github.com/repogoapp/host/internal/testhost"
)

// check is one method and a key its answer must carry: not byte equality,
// since `devices.list` rightly reports a different `you` to each caller.
type check struct {
	method string
	params any
	key    string // a key the result object must carry
}

// vocabulary is driven against a host whose files service serves root, which
// holds readme.txt. Mutations aim at a missing folder so every transport
// answers the same.
func vocabulary(root string) []check {
	file, missing := filepath.Join(root, "readme.txt"), filepath.Join(root, "missing")
	return []check{
		{method: "chats.list", params: map[string]any{"limit": 5}, key: "chats"},
		{method: "chats.info", params: map[string]any{"chat_id": "claude:missing"}, key: "id"},
		{method: "chats.messages", params: map[string]any{"chat_id": "claude:missing", "tail": true}, key: "events"},
		{method: "chats.outline", params: map[string]any{"chat_id": "claude:missing"}, key: "prompts"},
		{method: "chats.attachments", params: map[string]any{"chat_id": "claude:missing"}, key: "attachments"},
		{method: "chats.unsubscribe", key: "ok"},
		{method: "chats.viewing", key: "ok"},
		{method: "chats.queue", params: map[string]any{"chat_id": "claude:missing"}, key: "queued"},
		{method: "chats.tools_subscribe", params: map[string]any{"chat_id": "claude:missing", "call_ids": []string{"c1"}}, key: "tools"},
		{method: "chats.tools_unsubscribe", params: map[string]any{"chat_id": "claude:missing", "call_ids": []string{"c1"}}, key: "ok"},
		{method: "fs.unwatch", key: "ok"},
		{method: "host.status", key: "version"},
		{method: "host.ping", key: "ok"},
		{method: "host.options", key: "external_mcp"},
		// An empty name goes back to the machine's own: the test host keeps its default.
		{method: "host.rename", params: map[string]any{"name": ""}, key: "default_name"},
		{method: "devices.list", key: "devices"},
		{method: "devices.revoke", params: map[string]any{"id": "missing"}, key: "ok"},
		{method: "turns.list", key: "turns"},
		{method: "terminals.list", key: "sessions"},
		{method: "fs.list", params: map[string]any{"path": root}, key: "entries"},
		{method: "fs.read", params: map[string]any{"path": file}, key: "content"},
		{method: "fs.read_range", params: map[string]any{"path": file, "offset": 0, "length": 4}, key: "content"},
		{method: "fs.locate", params: map[string]any{"path": root, "files": []string{file, "missing.png"}}, key: "files"},
		{method: "fs.write", params: map[string]any{"path": file, "content": []byte("hello")}, key: "mod_time"},
		{method: "fs.replace", params: map[string]any{"path": file, "old": "hello", "new": "hello"}, key: "mod_time"},
		{method: "fs.search", params: map[string]any{"path": root, "query": "hello", "mode": "content"}, key: "results"},
		{method: "fs.mkdir", params: map[string]any{"path": filepath.Join(missing, "new")}, key: "ok"},
		{method: "fs.rename", params: map[string]any{"path": filepath.Join(missing, "a"), "new_path": filepath.Join(missing, "b")}, key: "ok"},
		{method: "fs.delete", params: map[string]any{"path": filepath.Join(missing, "a")}, key: "ok"},
		{method: "fs.render_swiftui", params: map[string]any{"path": root, "file": "readme.txt"}, key: "image"},
		{method: "projects.create", params: map[string]any{"name": ".refused"}, key: "path"},
		{method: "projects.add", params: map[string]any{"path": missing}, key: "path"},
		{method: "projects.delete", params: map[string]any{"path": missing}, key: "ok"},
		// A mirror pull with no rows and no cursor: the empty case is the one every
		// client starts from, and it must answer the same however it was reached.
		{method: "chats.sync", params: map[string]any{}, key: "upsert"},
		{method: "projects.list", key: "projects"},
		{method: "agents.list", params: map[string]any{"project": root}, key: "agents"},
		{method: "mcp.list", params: map[string]any{"project": root}, key: "root"},
		{method: "mcp.rename", params: map[string]any{"id": "missing", "label": "x"}, key: "ok"},
		{method: "mcp.set_enabled", params: map[string]any{"id": "missing", "project": root, "enabled": true}, key: "ok"},
		{method: "mcp.remove", params: map[string]any{"id": "missing"}, key: "ok"},
		{method: "tunnels.list", key: "tunnels"},
		// A test host has no tailnet, so a refresh answers at once.
		{method: "hosts.list", params: map[string]any{"refresh": true}, key: "hosts"},
		{method: "schedules.list", key: "schedules"},
		{method: "schedules.delete", params: map[string]any{"id": "missing"}, key: "ok"},
		{method: "reminders.list", key: "reminders"},
		{method: "reminders.create", params: map[string]any{"text": "Check the deploy", "in": "1h"}, key: "id"},
		{method: "reminders.delete", params: map[string]any{"id": "missing"}, key: "ok"},
		{method: "connect.list", params: map[string]any{"project": root, "targets": []map[string]string{{"target": "env:KEY", "scope": "plugins"}}}, key: "connections"},
		{method: "connect.get", params: map[string]any{"flow_id": "missing"}, key: "flow"},
		{method: "connect.start", params: map[string]any{"project": missing, "target": "env:KEY", "scope": "file:.env"}, key: "flow"},
		{method: "connect.submit", params: map[string]any{"flow_id": "missing", "step_id": "secret", "value": "v"}, key: "flow"},
		{method: "connect.callback", params: map[string]any{"state": "missing", "code": "c"}, key: "flow"},
		{method: "connect.cancel", params: map[string]any{"flow_id": "missing"}, key: "ok"},
		{method: "connect.disconnect", params: map[string]any{"flow_id": "missing"}, key: "flow"},
		{method: "env.sources.list", key: "sources"},
		{method: "env.sources.set", params: map[string]any{"handle": "readme", "path": file}, key: "source"},
		{method: "env.sources.remove", params: map[string]any{"handle": "missing"}, key: "ok"},
		{method: "env.read", params: map[string]any{"handles": []string{"missing"}}, key: "results"},
		{method: "env.pending", key: "requests"},
		{method: "env.provide", params: map[string]any{"request_id": "missing", "approved": false}, key: "ok"},
		{method: "browser.pending", key: "requests"},
		{method: "approvals.list", key: "approvals"},
		{method: "browser.respond", params: map[string]any{"request_id": "missing", "result": map[string]any{"ok": true}}, key: "ok"},
	}
}

// localOnly must be refused to every caller that did not prove it is on this
// machine. Listed here so the refusal is asserted rather than assumed.
var localOnly = []string{"pair.begin", "pair.status", "pair.self", "pair.reusable", "pair.reusable_revoke", "hosts.call"}

// unchecked is the vocabulary this suite deliberately does not drive, each with
// a reason. Anything else new fails TestEveryMethodIsAccountedFor, which is the
// point: a family added without a case here does not go unnoticed.
var unchecked = map[string]string{
	"chats.events":         "restricted to the calling MCP session, exercised by TestSwitchRoundTrip",
	"host.setup":           "shells out to gh and every agent CLI and asks the npm registry for versions; composition covered in internal/hostsetup",
	"host.update":          "downloads a release and restarts the host; covered in internal/hostupdate",
	"host.tls_rotate":      "replaces the host's TLS key and drops passthrough sockets; covered in internal/hosttls and internal/wsserver remote_test",
	"host.permissions":     "local only; runs a fresh probe of macOS permissions, covered in internal/permissions",
	"host.permissions_ask": "local only; shows a macOS dialog and opens System Settings, covered in internal/permissions",
	"host.keep_awake":      "local only; reads the Mac's battery and sudoers rule, covered in internal/power",
	"host.set_keep_awake":  "local only; shows macOS's password dialog and edits sudoers, covered in internal/power",
	"catalog.read":         "probes every agent CLI as host.setup does; covered with fakes in the catalog family suite",

	"assistants.list":   "reads the user's assistant apps through Accessibility; covered with a fake driver in internal/assistants",
	"assistants.get":    "same",
	"assistants.start":  "drives the user's assistant apps; covered with a fake driver in internal/assistants",
	"assistants.listen": "same",
	"assistants.stop":   "same",
	"voice.status":      "reads the Mac's installed driver and Core Audio; State is covered in internal/micdriver",
	"voice.install":     "local only; shows macOS's password dialog and restarts Core Audio",

	"approvals.ask": "plugins only; waits on a phone's answer, covered in internal/rpc/approvals",

	"dev.emit_event":   "local only; sends a client an event by hand, covered in internal/rpc/dev",
	"dev.send_alert":   "local only; pushes through the relay, covered in internal/rpc/dev and internal/push",
	"dev.ask_approval": "local only; waits on a phone's answer, covered in internal/rpc/dev",

	"devices.register_push": "paired-device token storage; loopback callers are denied",
	"devices.push_key":      "paired-device push key; loopback callers are denied; covered in internal/rpc/devices",
	"activities.set":        "plugins only, keyed by the calling plugin; covered in internal/stepactivity and its rpc family",
	"devices.hello":         "saves what the calling app draws; covered in internal/rpc/devices and internal/host",

	"pair.complete":        "admits a device; covered over pinned TLS in internal/wsserver remote_test",
	"pair.invite":          "parks a code on the pair host over HTTP; parking covered in internal/device park_test",
	"limits.read":          "reads the Keychain, an undocumented endpoint, and a codex subprocess",
	"limits.reset":         "spends a Codex reset credit; outcome parsing is in agentusage",
	"tools.update":         "runs the user's package manager",
	"tools.install":        "same, or the tool's installer",
	"tools.logout":         "runs a CLI's sign-out on this machine; covered with a fake CLI in internal/clitool",
	"tools.uninstall":      "removes a CLI from this machine; covered with a fake CLI in internal/clitool",
	"tools.accounts":       "runs the CLI's own account checks against its provider; covered with a fake provider in internal/clitool",
	"tools.select_account": "same",
	"tools.rename_account": "edits the CLI's own config files; covered with temporary files in internal/clitool",
	"tools.remove_account": "same, and runs the CLI's sign-out",
	"turns.get":            "needs a running turn",
	"turns.stop":           "needs a running turn",
	"turns.edit_queued":    "needs a queued turn; covered in internal/agent",
	"turns.remove_queued":  "needs a queued turn; covered in internal/agent",
	"turns.send_queued":    "needs a queued turn; covered in internal/agent",
	"projects.rename":      "needs a listed project; covered in internal/store",
	"schedules.save":       "needs an installed agent and a project; covered in internal/schedule",
	"projects.pin":         "needs a listed project; covered in internal/store",
	"turns.respond":        "needs a turn waiting on approval",
	"plugins.list":         "lists the plugins server's manifest, which needs Bun and the SDK the test host lacks; covered in internal/plugins",
	"plugins.get":          "same",
	"plugins.logs":         "reads the plugin log, which the test host opens empty; covered in internal/plugins",
	"plugins.call":         "runs the plugins server, which needs Bun and the SDK the test host lacks; covered in internal/plugins",
	"plugins.subscribe":    "same",
	"plugins.unsubscribe":  "same",
	"plugins.keys":         "same",
	"plugins.urls":         "same",
	"plugins.create_key":   "same",
	"plugins.delete_key":   "same",
	"plugins.create":       "writes into the environment's plugins folder; covered in internal/plugins and internal/rpc/plugins",
	"uploads.write":        "paired devices only, and loopback callers are denied; covered in internal/uploads",
	"uploads.remove":       "same",
	"chats.resolve":        "needs a chat cache; covered in the chats family suite",
	"chats.pin":            "needs a chat cache; covered in the chats family suite",
	"chats.update":         "writes provider files; covered in the chats family suite",
	"chats.delete":         "removes provider files; covered in the chats family suite",
	"chats.stop":           "needs a running turn; covered in internal/agent",
	"chats.wait":           "needs a running turn; covered in internal/agent",
	"chats.handoff":        "opens a terminal window on the Mac; the command is covered in internal/handoff",
	"chats.subagent":       "needs a session on disk; covered in the session package",
	"chats.workflow":       "needs a session on disk; covered in the agents package",
	"chats.send":           "would run an agent",
	"chats.subscribe":      "needs the live push lane",

	"fs.watch":          "starts a watcher and pushes; covered in the projectwatch package",
	"git.status":        "needs a real repository; covered in the git package",
	"git.changes":       "same",
	"git.branches":      "same",
	"git.fetch":         "same",
	"git.pull":          "mutates repositories; covered with temporary repos in the git package",
	"git.reset_hard":    "same",
	"git.switch_branch": "same",
	"git.create_branch": "same",
	"git.commit_push":   "same",

	"github.repos": "shells out to gh, which a build machine need not have, and it needs a signed-in account",
	"github.clone": "same, and it downloads a repository",

	"github.pr_create": "shells out to gh against a real repository with a remote, and opens a pull request",
	"github.publish":   "same, and it creates a repository on GitHub; covered with a fake gh in internal/github",

	"usage.history":     "scans the user's agent transcripts; covered with temporary homes in internal/agents (shipping_test.go)",
	"usage.time":        "reads the usage ledger's activity; covered in internal/shipping (activity_test.go)",
	"usage.record_time": "writes a device's screen time to the usage ledger; covered in internal/shipping (activity_test.go)",

	"forward.fetch":        "driven against a real dev server by TestForwardFetchOverEveryTransport",
	"forward.pipe_open":    "the pipe lane pushes, and pushes only reach a phone-side client; covered in internal/forward",
	"forward.pipe_send":    "same",
	"forward.pipe_close":   "same",
	"projects.detect_icon": "needs a real project directory; covered by the project core",
	"apps.list":            "reads the machine's simulators; covered in internal/apps and internal/screens",
	"apps.unwatch":         "covered in internal/apps",
	"apps.icon":            "needs an app apps.list found; covered in internal/apps",
	"apps.open":            "opens an app on a real simulator",
	"apps.run":             "builds an app with Xcode; covered in internal/project and internal/apps",
	"apps.package":         "builds an app with Xcode or Gradle; covered in internal/apps",
	"projects.hints":       "reads the machine's listening sockets; covered in internal/ports and internal/actions",

	"chats.start": "spawns an agent; covered in internal/chat and the Manager",

	"ports.list": "shells out to list every listening socket on the machine; covered in internal/ports",
	"ports.kill": "signals real processes",

	"screens.list":     "shells out to simctl, the Android SDK and Screen Sharing on the machine; parsing covered in internal/screens",
	"screens.boot":     "boots a real simulator or emulator",
	"screens.shutdown": "stops a real simulator or emulator",
	// The rest act on a running simulator, emulator or the Mac's display;
	// their routing, state and errors are covered in internal/screens.
	"screens.view":                        "reads a running device's settings",
	"screens.leave":                       "leaves a running device's room",
	"screens.set":                         "changes a running device's settings",
	"screens.rotate":                      "turns a running device",
	"screens.open_url":                    "opens a link on a running device",
	"screens.location":                    "sets a running device's location",
	"screens.push":                        "delivers a push to a running simulator",
	"screens.shake":                       "shakes a running simulator",
	"screens.memory_warning":              "needs a simulator's live view",
	"screens.screenshot":                  "captures a running device",
	"screens.save_screenshot":             "captures a running device to a file",
	"screens.elements":                    "reads a running device's screen; matching covered in internal/screens",
	"screens.tap":                         "touches a running device",
	"screens.wait":                        "reads a running device's screen until it changes",
	"screens.fold":                        "folds a running device",
	"screens.swipe":                       "touches a running device",
	"screens.type":                        "types on a running device",
	"screens.key":                         "presses a key on a running device",
	"screens.button":                      "presses a running device's button",
	"screens.launch":                      "opens an app on a running device",
	"screens.recording.start":             "records a running device",
	"screens.recording.stop":              "records a running device",
	"screens.captures.list":               "names screens through simctl and the Android SDK; covered in internal/screens",
	"screens.captures.delete":             "deletes a kept capture; covered in internal/screens",
	"screens.desktop.unlock":              "needs the paired phone's live Mac display",
	"screens.desktop.switch_space":        "needs the Mac display's live view",
	"screens.desktop.open_app":            "needs the Mac display's live view",
	"screens.desktop.quit_app":            "needs the Mac display's live view",
	"screens.desktop.focus_window":        "needs the Mac display's live view",
	"screens.desktop.press_window_button": "needs the Mac display's live view",
	"screens.desktop.tile_window":         "needs the Mac display's live view",
	"screens.desktop.launchpad":           "reads the Mac's installed apps, while Screen Sharing is on",
	"screens.desktop.icons":               "reads the Mac's app icons, while Screen Sharing is on",

	"git.diff":  "needs a real repository; covered in internal/git",
	"git.patch": "same",

	"actions.list":   "needs a real project directory; covered in the actions package",
	"actions.run":    "runs a shell command from the project's actions.json",
	"actions.start":  "same, detached",
	"actions.stop":   "needs a detached run",
	"actions.output": "needs a detached run",

	"terminals.create":      "spawns a login shell; covered in the terminal package",
	"terminals.subscribe":   "pushes the tab set; covered in the terminal package",
	"terminals.unsubscribe": "same",
	"terminals.attach":      "needs a live session",
	"terminals.detach":      "same",
	"terminals.input":       "same",
	"terminals.resize":      "same",
	"terminals.close":       "same",

	"mcp.call":            "calls a connected server's tools; covered against httptest servers in internal/mcp",
	"mcp.tokens":          "paired devices only, and loopback callers are denied; covered in internal/repogomcp",
	"approvals.answer":    "paired devices only, and loopback callers are denied; covered in internal/approvals",
	"mcp.delete_token":    "same",
	"mcp.sign_ins":        "same",
	"mcp.approve_sign_in": "same",
	"mcp.deny_sign_in":    "same",
	"mcp.sign_in_tools":   "same",
	"mcp.sign_in_status":  "same",
	"mcp.token_tools":     "same",
	"mcp.set_token_tools": "same",
	"mcp.set_token_mode":  "same",

	"tunnels.open":     "paired devices only, so it differs by transport on purpose; driven by TestPairedOnlyMethods",
	"host.options_set": "paired devices only, so it differs by transport on purpose; driven by TestPairedOnlyMethods",
	"hosts.authorize":  "paired devices only, and needs a host discovery found; denial driven by TestPairedOnlyMethods, the rest in internal/remotehost",
	"hosts.listing":    "paired devices only, and reads ~/.ssh/config; denial driven by TestPairedOnlyMethods, the rest in internal/remotehost",
	"tunnels.close":    "same",
}

// --- the host under test -----------------------------------------------------

type host struct {
	root      string
	router    *rpc.Router
	devices   *device.Store
	wsURL     string
	remoteURL string
	pin       [32]byte
	self      device.ID
}

// newHost serves every family over temporary data on all three transports;
// extra registers methods only a test needs, before anything can call them.
func newHost(t *testing.T, extra ...func(*rpc.Router)) *host {
	t.Helper()
	th := testhost.New(t)
	devices, root := th.Devices, th.Root
	router, err := registry.New(th.Config)
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	for _, register := range extra {
		register(router)
	}

	tr := testhost.Serve(t, devices, router)
	return &host{
		root:      root,
		router:    router,
		devices:   devices,
		wsURL:     tr.WS,
		remoteURL: tr.Remote,
		pin:       tr.Pin,
		self:      devices.Identity().ID,
	}
}

func (h *host) pair(t *testing.T) *device.Identity {
	t.Helper()
	id, err := device.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if err := h.devices.Add(device.Peer{
		ID: id.ID, Public: id.Public, Label: "Conformance phone", Client: device.Client{Platform: "ios"},
	}); err != nil {
		t.Fatalf("pair: %v", err)
	}
	return id
}

// caller is one way of reaching the host. The suite runs the same table through
// each of them.
type caller struct {
	name string
	call func(t *testing.T, method string, params any) (json.RawMessage, error)
}

func dial(t *testing.T, cfg hostclient.Config) *hostclient.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := hostclient.Dial(ctx, cfg)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func dialWS(t *testing.T, h *host, phone *device.Identity) *hostclient.Client {
	return dial(t, hostclient.Config{
		URL: h.wsURL, Identity: phone,
		Role: handshake.RoleClient, Platform: "ios",
	})
}

func callers(t *testing.T, h *host) []caller {
	t.Helper()
	phone := h.pair(t)
	overWS := dialWS(t, h, phone)
	overTLS := dial(t, hostclient.Config{
		URL: h.remoteURL, Identity: phone,
		Role: handshake.RoleClient, Platform: "ios", TLS: testhost.PinnedTLS(h.pin),
	})
	// The phone asks for compressed messages; every case runs through the codec too.
	deflated := dial(t, hostclient.Config{
		URL: h.remoteURL, Identity: phone,
		Role: handshake.RoleClient, Platform: "ios", TLS: testhost.PinnedTLS(h.pin), Deflate: true,
	})

	remote := func(c *hostclient.Client) func(*testing.T, string, any) (json.RawMessage, error) {
		return func(t *testing.T, method string, params any) (json.RawMessage, error) {
			t.Helper()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			var out json.RawMessage
			err := c.Call(ctx, method, params, &out)
			return out, err
		}
	}

	return []caller{
		// In process: what the loopback HTTP surface does, minus the socket.
		{name: "in-process", call: func(t *testing.T, method string, params any) (json.RawMessage, error) {
			t.Helper()
			b, err := json.Marshal(params)
			if err != nil {
				t.Fatal(err)
			}
			return h.router.Call(context.Background(), rpc.Caller{Device: h.self, Scope: rpc.ScopeLocal}, method, b)
		}},
		{name: "loopback-ws", call: remote(overWS)},
		{name: "remote-tls", call: remote(overTLS)},
		{name: "remote-tls-deflate", call: remote(deflated)},
	}
}

// --- the cases ---------------------------------------------------------------

// The whole point: one method, three ways in, same answer. Sameness, not
// success: a refusal counts as long as every transport refuses the same way.
func TestVocabularyAnswersTheSameOnEveryTransport(t *testing.T) {
	h := newHost(t)
	all := callers(t, h)

	for _, want := range vocabulary(h.root) {
		t.Run(want.method, func(t *testing.T) {
			type outcome struct {
				transport string
				code      int // 0 on success
			}
			outcomes := make([]outcome, 0, len(all))

			for _, c := range all {
				out, err := c.call(t, want.method, want.params)
				if err != nil {
					outcomes = append(outcomes, outcome{c.name, codeOf(err)})
					continue
				}
				var got map[string]json.RawMessage
				if err := json.Unmarshal(out, &got); err != nil {
					t.Fatalf("%s/%s: result is not an object: %v", c.name, want.method, err)
				}
				if _, ok := got[want.key]; !ok {
					t.Errorf("%s/%s: result has no %q (got %v)",
						c.name, want.method, want.key, slices.Collect(maps.Keys(got)))
				}
				outcomes = append(outcomes, outcome{c.name, 0})
			}

			first := outcomes[0]
			for _, o := range outcomes[1:] {
				if o.code != first.code {
					t.Errorf("%s answered %d over %s but %d over %s — the same method must not "+
						"depend on how the caller arrived",
						want.method, first.code, first.transport, o.code, o.transport)
				}
			}
		})
	}
}

// Both remote transports refuse a local-only method as denied, not missing:
// "your build is old" and "you are not allowed" send a user to different places.
func TestLocalOnlyMethodsAreRefusedRemotely(t *testing.T) {
	h := newHost(t)
	for _, c := range callers(t, h) {
		if c.name == "in-process" {
			continue // this caller IS the machine
		}
		for _, method := range localOnly {
			t.Run(c.name+"/"+method, func(t *testing.T) {
				_, err := c.call(t, method, nil)
				var rpcErr *jsonrpc.Error
				if !errors.As(err, &rpcErr) {
					t.Fatalf("%s answered %v, want a JSON-RPC error", method, err)
				}
				if rpcErr.Code != jsonrpc.CodeDenied {
					t.Errorf("%s answered code %d, want %d (denied)",
						method, rpcErr.Code, jsonrpc.CodeDenied)
				}
			})
		}
	}
}

// Opening a tunnel acts for the phone that asks, so the machine itself is
// refused and both remote transports are served.
func TestPairedOnlyMethods(t *testing.T) {
	h := newHost(t)
	expires := time.Now().Add(time.Hour).UnixMilli()
	for _, c := range callers(t, h) {
		t.Run(c.name, func(t *testing.T) {
			open := map[string]any{"slug": "conformance" + strings.ReplaceAll(c.name, "-", ""), "port": 3000, "expires_at": expires}
			if c.name == "in-process" {
				if _, err := c.call(t, "tunnels.open", open); !isCode(err, jsonrpc.CodeDenied) {
					t.Errorf("tunnels.open from the machine answered %v, want denied", err)
				}
				// Switching a host on for agents is a paired phone's tap, never a shell's.
				if _, err := c.call(t, "hosts.authorize", map[string]any{"id": "studio", "on": true}); !isCode(err, jsonrpc.CodeDenied) {
					t.Errorf("hosts.authorize from the machine answered %v, want denied", err)
				}
				// Opening the environment to outside apps is a paired phone's tap too.
				if _, err := c.call(t, "host.options_set", map[string]any{"key": "external_mcp", "value": true}); !isCode(err, jsonrpc.CodeDenied) {
					t.Errorf("host.options_set from the machine answered %v, want denied", err)
				}
				// So is asking for the user's SSH connections to be read and listed.
				if _, err := c.call(t, "hosts.listing", map[string]any{"on": true}); !isCode(err, jsonrpc.CodeDenied) {
					t.Errorf("hosts.listing from the machine answered %v, want denied", err)
				}
				return
			}
			for _, step := range []struct {
				method string
				params any
				key    string
			}{
				{"tunnels.open", open, "tunnel"},
				{"host.options_set", map[string]any{"key": "external_mcp", "value": false}, "external_mcp"},
				{"tunnels.close", map[string]any{"slug": open["slug"]}, "ok"},
			} {
				out, err := c.call(t, step.method, step.params)
				if err != nil {
					t.Fatalf("%s: %v", step.method, err)
				}
				var got map[string]json.RawMessage
				if err := json.Unmarshal(out, &got); err != nil || got[step.key] == nil {
					t.Fatalf("%s: result %s has no %q", step.method, out, step.key)
				}
			}
		})
	}
}

// An unknown method answers method-not-found and leaves the connection usable:
// a client from a newer build must not be able to kill its own socket by asking
// for something this host has not learned.
func TestUnknownMethodIsAnErrorNotADisconnect(t *testing.T) {
	h := newHost(t)
	for _, c := range callers(t, h) {
		t.Run(c.name, func(t *testing.T) {
			_, err := c.call(t, "devices.teleport", nil)
			if !isCode(err, jsonrpc.CodeMethodNotFound) && !errors.Is(err, rpc.ErrUnsupported) {
				t.Fatalf("unknown method answered %v, want method-not-found", err)
			}
			if _, err := c.call(t, "devices.list", nil); err != nil {
				t.Fatalf("connection unusable afterwards: %v", err)
			}
		})
	}
}

// Every registered method is driven here or explicitly excused. Without this a
// family lands with no conformance coverage and nothing says so.
func TestEveryMethodIsAccountedFor(t *testing.T) {
	h := newHost(t)

	covered := map[string]bool{}
	for _, c := range vocabulary(h.root) {
		covered[c.method] = true
	}
	for _, m := range localOnly {
		covered[m] = true
	}

	for _, name := range h.router.Names() {
		if covered[name] {
			continue
		}
		if _, excused := unchecked[name]; excused {
			continue
		}
		t.Errorf("%s is registered but neither driven nor listed in `unchecked` with a reason", name)
	}
	for name := range unchecked {
		if !slices.Contains(h.router.Names(), name) {
			t.Errorf("`unchecked` excuses %s, which no longer exists", name)
		}
	}
}

// forward.fetch reaches a real dev server on this host from every transport.
func TestForwardFetchOverEveryTransport(t *testing.T) {
	h := newHost(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/callback" {
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	port := srv.Listener.Addr().(*net.TCPAddr).Port

	for _, c := range callers(t, h) {
		t.Run(c.name, func(t *testing.T) {
			out, err := c.call(t, "forward.fetch", map[string]any{"port": port, "path": "/callback"})
			if err != nil {
				t.Fatalf("forward.fetch: %v", err)
			}
			var resp forward.Response
			if err := json.Unmarshal(out, &resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if resp.Status != 200 {
				t.Fatalf("status = %d, want the path to reach the dev server", resp.Status)
			}
		})
	}
}

func isCode(err error, code int) bool { return codeOf(err) == code }

// codeOf normalizes both error shapes onto the wire code. A remote caller gets
// a *jsonrpc.Error; the in-process caller gets the handler's own error, which
// rpc.Code maps the same way every transport does.
func codeOf(err error) int {
	if err == nil {
		return 0
	}
	var rpcErr *jsonrpc.Error
	if errors.As(err, &rpcErr) {
		return rpcErr.Code
	}
	return rpc.Code(err)
}
