// Package clientcontract generates the clients' wire contracts: Swift for iOS, Kotlin for Android.
package clientcontract

import (
	"encoding"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"
	"unicode"

	hostemit "github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/wiredoc"
)

var methodExports = map[string]bool{
	// Each family in the order its Register adds the methods.
	"actions.list": true, "actions.run": true, "actions.start": true, "actions.stop": true,

	"agents.list": true,

	"approvals.list": true, "approvals.answer": true,

	"apps.list": true, "apps.unwatch": true, "apps.icon": true, "apps.open": true, "apps.run": true,

	"assistants.list": true, "assistants.get": true, "assistants.start": true, "assistants.listen": true, "assistants.stop": true,

	"browser.pending": true, "browser.respond": true,

	"catalog.read": true,

	"chats.list": true, "chats.info": true, "chats.sync": true,
	"chats.messages": true, "chats.outline": true, "chats.attachments": true, "chats.subagent": true, "chats.workflow": true, "chats.tools_subscribe": true,
	"chats.tools_unsubscribe": true, "chats.send": true, "chats.start": true, "chats.resolve": true,
	"chats.pin": true, "chats.update": true, "chats.delete": true, "chats.stop": true,
	"chats.subscribe": true, "chats.unsubscribe": true, "chats.queue": true, "chats.handoff": true,

	"connect.list": true, "connect.get": true, "connect.start": true, "connect.submit": true,
	"connect.callback": true, "connect.cancel": true, "connect.disconnect": true,

	"devices.list": true, "devices.hello": true, "devices.register_push": true, "devices.revoke": true,
	"devices.push_key": true,

	"env.read": true,

	"env.sources.list": true, "env.sources.set": true, "env.sources.remove": true,

	"forward.fetch": true, "forward.pipe_open": true, "forward.pipe_send": true,
	"forward.pipe_close": true,

	"fs.list": true, "fs.watch": true, "fs.unwatch": true, "fs.read": true, "fs.read_range": true, "fs.locate": true, "fs.search": true,
	"fs.write": true, "fs.replace": true, "fs.delete": true, "fs.rename": true, "fs.mkdir": true, "fs.render_swiftui": true,

	"git.status": true, "git.changes": true, "git.branches": true, "git.diff": true, "git.patch": true,
	"git.fetch": true, "git.pull": true, "git.reset_hard": true, "git.switch_branch": true, "git.create_branch": true,
	"git.commit_push": true,

	"github.repos": true, "github.clone": true, "github.pr_create": true,
	"github.publish": true,

	"host.status": true, "host.ping": true, "host.setup": true, "host.rename": true, "host.options_set": true, "host.update": true,
	"hosts.list": true, "hosts.listing": true, "hosts.authorize": true,

	"limits.read": true, "limits.reset": true,

	"mcp.list": true, "mcp.rename": true, "mcp.set_enabled": true, "mcp.remove": true,
	"mcp.call": true, "mcp.tokens": true, "mcp.delete_token": true, "mcp.sign_ins": true,
	"mcp.approve_sign_in": true, "mcp.deny_sign_in": true, "mcp.sign_in_tools": true, "mcp.sign_in_status": true, "mcp.token_tools": true, "mcp.set_token_tools": true, "mcp.set_token_mode": true,

	"pair.invite": true,

	"plugins.list": true, "plugins.get": true, "plugins.logs": true, "plugins.call": true, "plugins.subscribe": true, "plugins.unsubscribe": true,
	"plugins.keys": true, "plugins.urls": true, "plugins.create_key": true, "plugins.delete_key": true,

	"ports.list": true, "ports.kill": true,

	"screens.list": true, "screens.boot": true, "screens.shutdown": true, "screens.view": true,
	"screens.leave": true, "screens.set": true, "screens.rotate": true, "screens.open_url": true,
	"screens.location": true, "screens.push": true, "screens.shake": true, "screens.memory_warning": true,
	"screens.screenshot": true, "screens.recording.start": true, "screens.recording.stop": true,
	"screens.captures.list": true, "screens.captures.delete": true,

	"screens.desktop.unlock":       true,
	"screens.desktop.switch_space": true, "screens.desktop.open_app": true, "screens.desktop.quit_app": true,
	"screens.desktop.focus_window": true, "screens.desktop.press_window_button": true, "screens.desktop.tile_window": true,
	"screens.desktop.launchpad": true, "screens.desktop.icons": true,

	"projects.list": true, "projects.detect_icon": true, "projects.hints": true, "projects.rename": true, "projects.pin": true,
	"projects.add": true, "projects.create": true, "projects.delete": true,

	"schedules.list": true, "schedules.save": true, "schedules.delete": true,

	"terminals.list": true, "terminals.create": true, "terminals.subscribe": true,
	"terminals.unsubscribe": true, "terminals.attach": true, "terminals.detach": true,
	"terminals.input": true, "terminals.resize": true, "terminals.close": true,

	"tools.install": true, "tools.update": true, "tools.uninstall": true, "tools.logout": true,
	"tools.accounts": true, "tools.select_account": true,
	"tools.rename_account": true, "tools.remove_account": true,

	"tunnels.open": true, "tunnels.close": true, "tunnels.list": true,

	"turns.list": true, "turns.get": true, "turns.stop": true, "turns.respond": true,
	"turns.edit_queued": true, "turns.remove_queued": true, "turns.send_queued": true,

	"uploads.write": true, "uploads.remove": true,

	"usage.history": true, "usage.time": true, "usage.record_time": true,
}

// appOnlyExports are the methods only the full iOS app names, never the App
// Clip. HostContract holds the rest; these, the app's own events
// (appOnlyEvents) and the types only they use go to HostAppContract
// (AppMethods), a target the Clip never links, so it doesn't carry them. A
// method the Clip starts to name leaves this list.
var appOnlyExports = map[string]bool{
	"agents.list": true,

	"approvals.list": true, "approvals.answer": true,

	"apps.list": true, "apps.unwatch": true, "apps.icon": true, "apps.open": true, "apps.run": true,

	"assistants.list": true, "assistants.get": true, "assistants.start": true, "assistants.listen": true, "assistants.stop": true,

	"browser.pending": true, "browser.respond": true,

	"catalog.read": true,

	"connect.list": true,

	"env.read": true,

	"env.sources.list": true, "env.sources.set": true, "env.sources.remove": true,

	"fs.locate": true, "fs.replace": true, "fs.render_swiftui": true,

	"host.ping": true,

	"mcp.list": true, "mcp.rename": true, "mcp.set_enabled": true, "mcp.remove": true,
	"mcp.call": true, "mcp.tokens": true, "mcp.delete_token": true, "mcp.sign_ins": true, "mcp.approve_sign_in": true,
	"mcp.deny_sign_in": true, "mcp.sign_in_tools": true, "mcp.sign_in_status": true, "mcp.token_tools": true,
	"mcp.set_token_tools": true, "mcp.set_token_mode": true,

	"plugins.list": true, "plugins.get": true, "plugins.logs": true, "plugins.call": true, "plugins.subscribe": true,
	"plugins.unsubscribe": true, "plugins.keys": true, "plugins.urls": true, "plugins.create_key": true, "plugins.delete_key": true,

	"projects.hints": true,

	"schedules.list": true, "schedules.save": true, "schedules.delete": true,

	"screens.list": true, "screens.boot": true, "screens.shutdown": true, "screens.view": true,
	"screens.leave": true, "screens.set": true, "screens.rotate": true, "screens.open_url": true,
	"screens.location": true, "screens.push": true, "screens.shake": true, "screens.memory_warning": true,
	"screens.screenshot": true, "screens.recording.start": true, "screens.recording.stop": true,
	"screens.captures.list": true, "screens.captures.delete": true,

	"screens.desktop.unlock":       true,
	"screens.desktop.switch_space": true, "screens.desktop.open_app": true, "screens.desktop.quit_app": true,
	"screens.desktop.focus_window": true, "screens.desktop.press_window_button": true, "screens.desktop.tile_window": true,
	"screens.desktop.launchpad": true, "screens.desktop.icons": true,

	"tools.accounts": true, "tools.select_account": true, "tools.rename_account": true,
	"tools.remove_account": true,

	"tunnels.open": true, "tunnels.close": true, "tunnels.list": true,

	"uploads.write": true, "uploads.remove": true,

	"usage.history": true, "usage.time": true, "usage.record_time": true,
}

// appOnlyEvents are the events only the full iOS app subscribes to, never the
// App Clip: with the types only they reach, they go to HostAppContract beside
// the app's own methods. An event the Clip starts to watch leaves this list.
var appOnlyEvents = map[string]bool{
	"approvals.changed": true, "apps.changed": true, "assistants.changed": true,
	"mcp.changed": true, "mcp.sign_in_completed": true, "mcp.sign_in_started": true, "mcp.sign_in_answered": true,
	"plugins.data": true, "plugins.logged": true, "schedules.changed": true,
	"screens.changed": true, "screens.view_changed": true, "screens.desktop_changed": true,
	"tools.accounts_changed": true, "tunnels.changed": true,
}

// appOnlyWire are the families whose stream types (rpc.WireIn, rpc.WireOut)
// only the full app and the watch read.
var appOnlyWire = map[string]bool{"screens": true}

// sharedEvent picks HostContract's events: the exported ones, less the app's own.
func sharedEvent(method string) bool { return EventExports[method] != "" && !appOnlyEvents[method] }

// sharedWire picks the stream types HostContract holds.
func sharedWire(t reflect.Type) bool { return !appOnlyWire[typeFamilies[t.PkgPath()]] }

// sharedExport picks HostContract's methods: the phone's, less the app's own.
func sharedExport(name string) bool { return methodExports[name] && !appOnlyExports[name] }

// memberLine is one method's constant, in its family's namespace.
type memberLine struct{ namespace, text string }

// methodsGen generates the client's method types: the bodies of types the event
// file does not own, each family's method constants, and each method's
// constant by wire name. exported picks the methods; nil takes
// methodExports, the phone's.
func methodsGen(specs []rpc.Spec, exported func(string) bool) (*swiftGen, *swiftGen, map[string]string, map[string]memberLine) {
	return methodsGenFor(specs, exported, false)
}

// methodsGenFor is methodsGen; shared leaves out what HostContract doesn't
// hold: the app's own stream types, and it owns the types only the app's own
// events would otherwise own.
func methodsGenFor(specs []rpc.Spec, exported func(string) bool, shared bool) (*swiftGen, *swiftGen, map[string]string, map[string]memberLine) {
	if exported == nil {
		exported = func(name string) bool { return methodExports[name] }
	}
	g := &swiftGen{names: map[reflect.Type]string{}, dirs: map[reflect.Type]int{}}
	var exports []rpc.Spec
	for _, s := range specs {
		if !s.MCPOnly && exported(s.Name) {
			exports = append(exports, s)
			g.methods = append(g.methods, s)
			g.collect(s.Params, map[reflect.Type]bool{})
			g.collect(s.Result, map[reflect.Type]bool{})
			g.markDir(s.Params, encodes)
			g.markDir(s.Result, decodes)
		}
	}
	wireIn, wireOut := rpc.WireTypes()
	if shared {
		wireIn, wireOut = filterTypes(wireIn, sharedWire), filterTypes(wireOut, sharedWire)
	}
	for _, t := range wireIn {
		g.collect(t, map[reflect.Type]bool{})
		g.markDir(t, encodes)
	}
	for _, t := range wireOut {
		g.collect(t, map[reflect.Type]bool{})
		g.markDir(t, decodes)
	}
	g.assignNames()
	events := eventGenerator(hostemit.Catalog(), nil)
	for typ, name := range events.names {
		g.names[typ] = name
	}
	found := map[string]bool{}
	members := map[string]string{}
	lines := map[string]memberLine{}
	for _, s := range exports {
		found[s.Name] = true
		split := strings.LastIndexByte(s.Name, '.')
		family, method := s.Name[:split], s.Name[split+1:]
		namespace := swiftFamily(family)
		base := namespace + "." + pascal(method)
		if strings.EqualFold(s.Result.Name(), pascal(method)+"Result") {
			owner, _, _ := strings.Cut(g.names[s.Result], ".")
			g.names[s.Result] = owner + "." + pascal(method) + "Result"
		}
		p := base + "Params"
		g.queue = append(g.queue, pending{s.Params, p})
		r := g.typeRef(s.Result, base+"Result")
		line := fmt.Sprintf("  public static let %s = HostAPIMethod<%s, %s>(%q)\n", swiftIdent(method), "HostAPI."+p, r, s.Name)
		members[namespace] += line
		lines[s.Name] = memberLine{namespace, line}
	}
	for name := range methodExports {
		if exported(name) && !found[name] {
			panic("unknown Swift export: " + name)
		}
	}
	for _, t := range append(wireIn, wireOut...) {
		g.typeRef(t, "")
	}
	g.drain()
	owned := events.bodies
	if shared {
		owned = eventGenerator(hostemit.Catalog(), sharedEvent).bodies
	}
	for name := range owned {
		delete(g.bodies, name)
	}
	for name := range appOnlyExports {
		if !methodExports[name] {
			panic("app-only Swift export isn't exported: " + name)
		}
	}
	return g, events, members, lines
}

func filterTypes(types []reflect.Type, keep func(reflect.Type) bool) []reflect.Type {
	var out []reflect.Type
	for _, t := range types {
		if keep(t) {
			out = append(out, t)
		}
	}
	return out
}

// withBodies adds each type's body to its family's members, but for the
// event file's.
func withBodies(g *swiftGen, members map[string]string) {
	for _, name := range g.order {
		body, ok := g.bodies[name]
		if !ok {
			continue // the event file owns it
		}
		family, _, _ := strings.Cut(name, ".")
		members[family] += "\n" + body
	}
}

// Methods is HostContract's HostAPI.swift: every exported method but the
// full app's own (AppMethods), with the namespaces of all of them.
func Methods(specs []rpc.Spec) string {
	g, events, members, _ := methodsGenFor(specs, sharedExport, true)
	withBodies(g, members)
	all, _, allMembers, _ := methodsGen(specs, nil)
	withBodies(all, allMembers)
	// The app's file extends these namespaces and may use JSONValue: both live here.
	if strings.Contains(fmt.Sprint(allMembers), "Shared.JSONValue") {
		members["Shared"] += "\n" + swiftJSONValue
	}
	for family := range allMembers {
		if _, ok := members[family]; !ok {
			members[family] = ""
		}
	}
	for _, name := range events.names {
		family, _, _ := strings.Cut(name, ".")
		if _, ok := members[family]; !ok {
			members[family] = ""
		}
	}
	families := make([]string, 0, len(members))
	for family := range members {
		families = append(families, family)
	}
	sort.Strings(families)
	var b strings.Builder
	b.WriteString("// Generated by `go test ./internal/rpc/conformance -update` in apps/host. Do not edit.\n\nimport Foundation\n\n")
	b.WriteString(swiftPrelude)
	b.WriteString("\npublic nonisolated enum HostAPI {\n")
	for _, family := range families {
		fmt.Fprintf(&b, "  public nonisolated enum %s {}\n", family)
	}
	b.WriteString("}\n")
	for _, family := range families {
		fmt.Fprintf(&b, "\nextension HostAPI.%s {\n%s}\n", family, members[family])
	}
	b.WriteString(toolList(specs))
	return b.String()
}

// AppMethods is HostAppContract's HostAPI+App.swift: the full app's own methods
// (appOnlyExports) and events (appOnlyEvents) with the types only they use,
// as extensions of HostContract's namespaces.
func AppMethods(specs []rpc.Spec) string {
	shared, _, _, _ := methodsGenFor(specs, sharedExport, true)
	all, events, _, lines := methodsGen(specs, nil)
	catalog := hostemit.Catalog()
	sharedEvents := eventGenerator(catalog, sharedEvent).bodies
	members := map[string]string{}
	for _, s := range specs {
		if line, ok := lines[s.Name]; ok && appOnlyExports[s.Name] {
			members[line.namespace] += line.text
		}
	}
	for _, name := range all.order {
		body, ok := all.bodies[name]
		if !ok {
			continue // an event owns it
		}
		if sharedBody, ok := shared.bodies[name]; ok {
			if sharedBody != body {
				panic("Swift type differs between HostContract and the app's contract: " + name)
			}
			continue
		}
		family, _, _ := strings.Cut(name, ".")
		members[family] += "\n" + body
	}
	// What only the app's own events reach, in the events file's order.
	names := make([]string, 0, len(events.bodies))
	for name := range events.bodies {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if _, ok := sharedEvents[name]; ok {
			continue // HostEvents.swift
		}
		if _, ok := shared.bodies[name]; ok {
			continue // a shared method uses it: HostAPI.swift
		}
		family, _, _ := strings.Cut(name, ".")
		members[family] += "\n" + events.bodies[name]
	}
	families := make([]string, 0, len(members))
	for family := range members {
		families = append(families, family)
	}
	sort.Strings(families)
	var b strings.Builder
	b.WriteString("// Generated by `go test ./internal/rpc/conformance -update` in apps/host. Do not edit.\n")
	b.WriteString("// The full app's own host methods and events (clientcontract.appOnlyExports,\n")
	b.WriteString("// appOnlyEvents), kept out of HostContract so the App Clip doesn't carry them.\n\nimport Foundation\nimport HostContract\n\n")
	b.WriteString(swiftAppKey)
	for _, family := range families {
		fmt.Fprintf(&b, "\nextension HostAPI.%s {\n%s}\n", family, members[family])
	}
	for _, ev := range catalog {
		name, ok := EventExports[ev.Method()]
		if !ok || !appOnlyEvents[ev.Method()] {
			continue
		}
		_, inEvents := sharedEvents[name]
		_, inMethods := shared.bodies[name]
		if inEvents || inMethods {
			panic("app-only Swift event's type is HostContract's, so the event is too: " + ev.Method())
		}
		fmt.Fprintf(&b, "\nextension HostAPI.%s: HostEvent {\n  public static let method = %q\n}\n", name, ev.Method())
	}
	return b.String()
}

// swiftAppKey is HostContract's HostKey for the app's file: that one is
// internal to its module.
const swiftAppKey = `/// HostContract's coding key, which is internal to it.
private nonisolated struct HostKey: CodingKey, ExpressibleByStringLiteral {
  let stringValue: String
  var intValue: Int? { nil }
  init(stringValue: String) { self.stringValue = stringValue }
  init?(intValue: Int) { nil }
  init(stringLiteral value: String) { stringValue = value }
}
`

// toolList is the methods marked rpc.Tool, which cards call as `repogo:<method>`:
// whether each only reads, and the events after which a read answers differently.
func toolList(specs []rpc.Spec) string {
	var b strings.Builder
	b.WriteString("\nextension HostAPI {\n  public static let tools: [String: HostAPITool] = [\n")
	for _, s := range specs {
		if s.Tool == "" || s.MCPOnly {
			continue
		}
		events := make([]string, len(s.LiveOn))
		for i, ev := range s.LiveOn {
			events[i] = fmt.Sprintf("%q", ev)
		}
		fmt.Fprintf(&b, "    %q: HostAPITool(readOnly: %t, liveOn: [%s]),\n", s.Name, s.Effect == rpc.Reads, strings.Join(events, ", "))
	}
	b.WriteString("  ]\n}\n")
	return b.String()
}

// Initialisms use their conventional uppercase spelling in family namespaces.
func swiftFamily(family string) string {
	switch family {
	case "mcp", "fs", "rpc":
		return strings.ToUpper(family)
	default:
		return pascal(family)
	}
}

const swiftPrelude = `public protocol HostEvent: Decodable {
  static var method: String { get }
}

/// A family's ordered events, decoded by their full wire names.
public protocol HostEventFamily: Sendable {
  static var family: String { get }
  static func decode(method: String, data: Data) throws -> Self?
}

/// The one coding key of every generated type, written as its wire name
/// (forKey: "chat_id"). A CodingKeys enum per type costs about 2 KB of code each.
nonisolated struct HostKey: CodingKey, ExpressibleByStringLiteral {
  let stringValue: String
  var intValue: Int? { nil }
  init(stringValue: String) { self.stringValue = stringValue }
  init?(intValue: Int) { nil }
  init(stringLiteral value: String) { stringValue = value }
}

public nonisolated struct HostAPIMethod<Params: Encodable & Sendable, Result: Decodable & Sendable>: Sendable {
  public let name: String
  public init(_ name: String) { self.name = name }
}

/// A method agents and cards may call: a read feeds a card's Data and reloads
/// on its liveOn events; any other runs only from a tap.
public nonisolated struct HostAPITool: Sendable {
  public let readOnly: Bool
  public let liveOn: [String]
}
`

const swiftJSONValue = `  /// Any JSON the host sends untyped.
  public nonisolated enum JSONValue: Codable, Hashable, Sendable {
    case null, bool(Bool), number(Double), string(String), array([JSONValue]), object([String: JSONValue])

    public init(from decoder: Decoder) throws {
      let c = try decoder.singleValueContainer()
      if c.decodeNil() { self = .null }
      else if let v = try? c.decode(Bool.self) { self = .bool(v) }
      else if let v = try? c.decode(Double.self) { self = .number(v) }
      else if let v = try? c.decode(String.self) { self = .string(v) }
      else if let v = try? c.decode([JSONValue].self) { self = .array(v) }
      else { self = .object(try c.decode([String: JSONValue].self)) }
    }

    public func encode(to encoder: Encoder) throws {
      var c = encoder.singleValueContainer()
      switch self {
      case .null: try c.encodeNil()
      case .bool(let v): try c.encode(v)
      case .number(let v): try c.encode(v)
      case .string(let v): try c.encode(v)
      case .array(let v): try c.encode(v)
      case .object(let v): try c.encode(v)
      }
    }
  }
`

type swiftGen struct {
	names        map[reflect.Type]string // Go struct → Swift name
	seen         []reflect.Type
	bodies       map[string]string
	order        []string // bodies' names, each after the type that first uses it
	queue        []pending
	dirs         map[reflect.Type]int    // encodes, decodes, or both
	props        map[string][]prop       // Swift name → its stored properties, in init order
	conformances map[string]string       // Swift name → the conformance its struct declares
	types        map[string]reflect.Type // each body's Go type, for the Kotlin contract
	methods      []rpc.Spec              // the exported methods, in Register order
}

// prop is one stored property of a generated struct.
type prop struct {
	swift, json, ty string
	optional        bool
}

const (
	encodes = 1 << iota
	decodes
)

func (g *swiftGen) markDir(t reflect.Type, d int) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
		if t == wiredoc.RawMessage {
			return
		}
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct || t == timeT || g.dirs[t]&d != 0 {
		return
	}
	g.dirs[t] |= d
	for _, f := range wiredoc.Fields(t) {
		g.markDir(f.Type, d)
	}
}

// conformance gives a type only the direction it crosses the wire: Codable
// everywhere costs the App Clip about a fifth more.
func (g *swiftGen) conformance(t reflect.Type) string {
	if t.PkgPath() == "github.com/repogoapp/host/internal/agentusage" || (t.PkgPath() == "github.com/repogoapp/host/internal/clitool" && t.Name() == "Account") {
		return "Codable"
	}
	if (t.PkgPath() == "github.com/repogoapp/host/internal/git" && (t.Name() == "Status" || t.Name() == "ChangeSet" || t.Name() == "FileChange")) ||
		(t.PkgPath() == "github.com/repogoapp/host/internal/files" && t.Name() == "Entry") {
		return "Codable"
	}
	if (t.PkgPath() == "github.com/repogoapp/host/internal/store" && t.Name() == "Project") ||
		(t.PkgPath() == "github.com/repogoapp/host/internal/rpc/projects" && t.Name() == "ListResult") ||
		t.PkgPath() == "github.com/repogoapp/host/internal/agentcatalog" ||
		(t.PkgPath() == "github.com/repogoapp/host/internal/actions" && (t.Name() == "Action" || t.Name() == "Run" || t.Name() == "Snapshot")) {
		return "Codable"
	}
	// The agent picker paints the last host.setup it saved before asking again.
	if (t.PkgPath() == "github.com/repogoapp/host/internal/hostsetup" && (t.Name() == "Setup" || t.Name() == "Agent")) ||
		(t.PkgPath() == "github.com/repogoapp/host/internal/clitool" && t.Name() == "Install") ||
		(t.PkgPath() == "github.com/repogoapp/host/internal/clilogin" && t.Name() == "Code") ||
		(t.PkgPath() == "github.com/repogoapp/host/internal/hostinfo" && t.Name() == "Release") ||
		(t.PkgPath() == "github.com/repogoapp/host/internal/hostoptions" && t.Name() == "Options") ||
		(t.PkgPath() == "github.com/repogoapp/host/internal/github" && t.Name() == "CloneFolder") {
		return "Codable"
	}
	// The phone saves each host's schedules to show them while it is offline.
	if t.PkgPath() == "github.com/repogoapp/host/internal/schedule" ||
		(t.PkgPath() == "github.com/repogoapp/host/internal/store" && t.Name() == "Schedule") ||
		(t.PkgPath() == "github.com/repogoapp/host/internal/agent" && t.Name() == "TurnConfig") {
		return "Codable"
	}
	// The phone caches each chat's newest transcript rows to paint on open.
	if (t.PkgPath() == "github.com/repogoapp/host/internal/chatwire" && (t.Name() == "Message" || t.Name() == "ChatEvent" || t.Name() == "Tool" || t.Name() == "Todo")) ||
		(t.PkgPath() == "github.com/repogoapp/host/internal/store" && (t.Name() == "ForkEvent" || t.Name() == "SwitchEvent" || t.Name() == "SwitchEndpoint")) ||
		(t.PkgPath() == "github.com/repogoapp/host/internal/chatlive" && t.Name() == "Appended") ||
		(t.PkgPath() == "github.com/repogoapp/host/internal/toollabel" && (t.Name() == "Lines" || t.Name() == "Metadata")) {
		return "Codable"
	}
	// The phone saves chat rows as sent, to paint the drawer and the widgets offline.
	if (t.PkgPath() == "github.com/repogoapp/host/internal/store" && t.Name() == "Chat") ||
		(t.PkgPath() == "github.com/repogoapp/host/internal/chatlive" && t.Name() == "Changed") {
		return "Codable"
	}
	// Battery is persisted in widget snapshots; status is encoded for diagnostics.
	if (t.PkgPath() == "github.com/repogoapp/host/internal/power" && t.Name() == "Battery") ||
		(t.PkgPath() == "github.com/repogoapp/host/internal/hostinfo" && t.Name() == "Status") ||
		(t.PkgPath() == "github.com/repogoapp/host/internal/hostinfo" && (t.Name() == "Network" || t.Name() == "Tailscale" || t.Name() == "Storage" || t.Name() == "Device" || t.Name() == "TLSKey")) ||
		(t.PkgPath() == "github.com/repogoapp/host/internal/hostupdate" && (t.Name() == "Waiting" || t.Name() == "Busy")) {
		return "Codable"
	}
	switch g.dirs[t] {
	case encodes:
		return "Encodable"
	case decodes:
		return "Decodable"
	}
	return "Codable"
}

type pending struct {
	t    reflect.Type
	name string
}

var (
	timeT          = reflect.TypeOf(time.Time{})
	marshalerT     = reflect.TypeOf((*json.Marshaler)(nil)).Elem()
	textMarshalerT = reflect.TypeFor[encoding.TextMarshaler]()
)

func (g *swiftGen) collect(t reflect.Type, seen map[reflect.Type]bool) {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
		if t == wiredoc.RawMessage || (t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8) {
			return
		}
		t = t.Elem()
	}
	if _, ok := enumValues(t); ok && !seen[t] {
		seen[t] = true
		g.seen = append(g.seen, t)
		return
	}
	if t.Kind() != reflect.Struct || seen[t] || t == timeT {
		return
	}
	seen[t] = true
	if t.Name() != "" {
		g.seen = append(g.seen, t)
	}
	for _, f := range wiredoc.Fields(t) {
		g.collect(f.Type, seen)
	}
}

// Ownership is explicit so exporting another family never renames existing types.
var typeFamilies = map[string]string{
	"github.com/repogoapp/host/internal/apps":          "apps",
	"github.com/repogoapp/host/internal/rpc/apps":      "apps",
	"github.com/repogoapp/host/internal/chatwire":      "chats",
	"github.com/repogoapp/host/internal/toollabel":     "chats",
	"github.com/repogoapp/host/internal/agentusage":    "limits",
	"github.com/repogoapp/host/internal/rpc/shipping":  "usage",
	"github.com/repogoapp/host/internal/shipping":      "usage",
	"github.com/repogoapp/host/internal/rpc/devices":   "devices",
	"github.com/repogoapp/host/internal/device":        "devices",
	"github.com/repogoapp/host/internal/rpc/git":       "git",
	"github.com/repogoapp/host/internal/git":           "git",
	"github.com/repogoapp/host/internal/projectwatch":  "git",
	"github.com/repogoapp/host/internal/rpc/chats":     "chats",
	"github.com/repogoapp/host/internal/chat":          "chats",
	"github.com/repogoapp/host/internal/chatlive":      "chats",
	"github.com/repogoapp/host/internal/rpc/projects":  "projects",
	"github.com/repogoapp/host/internal/project":       "projects",
	"github.com/repogoapp/host/internal/projectsync":   "projects",
	"github.com/repogoapp/host/internal/hints":         "projects",
	"github.com/repogoapp/host/internal/store":         "projects",
	"github.com/repogoapp/host/internal/rpc/actions":   "actions",
	"github.com/repogoapp/host/internal/actions":       "actions",
	"github.com/repogoapp/host/internal/rpc/plugins":   "plugins",
	"github.com/repogoapp/host/internal/plugins":       "plugins",
	"github.com/repogoapp/host/internal/agentcatalog":  "agents",
	"github.com/repogoapp/host/internal/rpc/terminals": "terminals",
	"github.com/repogoapp/host/internal/terminal":      "terminals",
	"github.com/repogoapp/host/internal/rpc/ports":     "ports",
	"github.com/repogoapp/host/internal/ports":         "ports",
	"github.com/repogoapp/host/internal/rpc/screens":   "screens",
	"github.com/repogoapp/host/internal/screens":       "screens",
	"github.com/repogoapp/host/internal/rpc/forward":   "forward",
	"github.com/repogoapp/host/internal/forward":       "forward",

	"github.com/repogoapp/host/internal/rpc/host":    "host",
	"github.com/repogoapp/host/internal/hostinfo":    "host",
	"github.com/repogoapp/host/internal/hostsetup":   "host",
	"github.com/repogoapp/host/internal/hostoptions": "host",
	"github.com/repogoapp/host/internal/hostupdate":  "host",
	"github.com/repogoapp/host/internal/power":       "host",
	"github.com/repogoapp/host/internal/rpc/github":  "github",
	"github.com/repogoapp/host/internal/github":      "github",
	"github.com/repogoapp/host/internal/rpc/turns":   "agents",
	"github.com/repogoapp/host/internal/agent":       "agents",
	"github.com/repogoapp/host/internal/rpc/agents":  "agents",
	"github.com/repogoapp/host/internal/clilogin":    "tools",
	"github.com/repogoapp/host/internal/clitool":     "tools",
	"github.com/repogoapp/host/internal/rpc/tools":   "tools",
	"github.com/repogoapp/host/internal/rpc/browser": "browser",
	"github.com/repogoapp/host/internal/rpc/catalog": "catalog",
	"github.com/repogoapp/host/internal/repogomcp":   "browser",
	"github.com/repogoapp/host/internal/rpc/env":     "env",
	"github.com/repogoapp/host/internal/envsource":   "env",
	"github.com/repogoapp/host/internal/files":       "fs",
	"github.com/repogoapp/host/internal/rpc":         "shared",
	"github.com/repogoapp/host/internal/outcome":     "shared",
	"github.com/repogoapp/host/internal/rpc/mcp":     "mcp",
	"github.com/repogoapp/host/internal/mcp":         "mcp",
	"github.com/repogoapp/host/internal/rpc/tunnels": "tunnels",
	"github.com/repogoapp/host/internal/tunnel":      "tunnels",
	"github.com/repogoapp/host/internal/rpc/fs":      "fs",

	"github.com/repogoapp/host/internal/rpc/schedules": "schedules",
	"github.com/repogoapp/host/internal/schedule":      "schedules",

	"github.com/repogoapp/host/internal/rpc/connect": "connect",
	"github.com/repogoapp/host/internal/connect":     "connect",

	"github.com/repogoapp/host/internal/rpc/reminders": "reminders",
	"github.com/repogoapp/host/internal/reminder":      "reminders",

	"github.com/repogoapp/host/internal/rpc/hosts":  "hosts",
	"github.com/repogoapp/host/internal/remotehost": "hosts",

	"github.com/repogoapp/host/internal/rpc/uploads":   "uploads",
	"github.com/repogoapp/host/internal/rpc/pairing":   "pair",
	"github.com/repogoapp/host/internal/stepactivity":  "activities",
	"github.com/repogoapp/host/internal/uploads":       "uploads",
	"github.com/repogoapp/host/internal/rpc/approvals": "approvals",
	"github.com/repogoapp/host/internal/approvals":     "approvals",

	"github.com/repogoapp/host/internal/rpc/assistants": "assistants",
	"github.com/repogoapp/host/internal/assistants":     "assistants",

	"github.com/repogoapp/host/internal/rpc/voice": "voice",

	"github.com/repogoapp/host/internal/rpc/dev": "dev",

	"github.com/repogoapp/host/internal/permissions": "host",

	"github.com/repogoapp/host/internal/swiftpreview": "fs",
}

func (g *swiftGen) assignNames() {
	for _, t := range g.seen {
		family, ok := typeFamilies[t.PkgPath()]
		if !ok {
			panic("declare Swift wire family for " + t.PkgPath())
		}
		if t.PkgPath() == "github.com/repogoapp/host/internal/store" {
			switch t.Name() {
			case "Chat", "ChatCursor", "ForkEvent", "SwitchEvent", "SwitchEndpoint", "OutlinePrompt", "ChatAttachment", "Queue", "QueuedTurn", "SyncParams", "SyncResult":
				family = "chats"
			case "Schedule":
				family = "schedules"
			case "Reminder":
				family = "reminders"
			}
		}
		if t.PkgPath() == "github.com/repogoapp/host/internal/projectwatch" && (t.Name() == "FilesChanged" || t.Name() == "FileChange") {
			family = "fs"
		}
		name := cleanName(t.Name())
		// FilesChanged shares projectwatch with git's Changed; in Swift it is FS.Changed.
		if t.PkgPath() == "github.com/repogoapp/host/internal/projectwatch" && t.Name() == "FilesChanged" {
			name = "Changed"
		}
		if swiftTypeNames[name] {
			name += "Value"
		}
		g.names[t] = swiftFamily(family) + "." + name
	}
}

// typeRef is the Swift spelling of t; hint names an anonymous struct.
func (g *swiftGen) typeRef(t reflect.Type, hint string) string {
	switch {
	case t.Kind() == reflect.Pointer:
		// A pointer is its element, optional; *time.Time must not read as a marshaler.
		return strings.TrimSuffix(g.typeRef(t.Elem(), hint), "?") + "?"
	case t == wiredoc.RawMessage:
		return "HostAPI.Shared.JSONValue"
	case t == reflect.TypeFor[json.Number]():
		panic("unsupported JSON number: " + t.String())
	case t == timeT:
		return "String"
	case isEnum(t):
		name, ok := g.names[t]
		if !ok {
			panic("enum without a wire family: " + t.String())
		}
		g.queue = append(g.queue, pending{t, name})
		return "HostAPI." + name
	case t.Implements(marshalerT) || reflect.PointerTo(t).Implements(marshalerT) ||
		t.Implements(textMarshalerT) || reflect.PointerTo(t).Implements(textMarshalerT):
		panic("unsupported custom marshaler: " + t.String())
	}
	switch t.Kind() {
	case reflect.Pointer:
		return strings.TrimSuffix(g.typeRef(t.Elem(), hint), "?") + "?"
	case reflect.String:
		return "String"
	case reflect.Bool:
		return "Bool"
	case reflect.Int64:
		return "Int64"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32:
		return "Int"
	case reflect.Float32, reflect.Float64:
		return "Double"
	case reflect.Slice, reflect.Array:
		if t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 {
			return "Data"
		}
		return "[" + g.typeRef(t.Elem(), hint+"Item") + "]"
	case reflect.Map:
		if t.Key().Kind() != reflect.String {
			panic("unsupported map key: " + t.String())
		}
		return "[String: " + g.typeRef(t.Elem(), hint+"Value") + "]"
	case reflect.Interface:
		if t.NumMethod() != 0 {
			panic("unsupported interface: " + t.String())
		}
		return "HostAPI.Shared.JSONValue"
	case reflect.Struct:
		name, ok := g.names[t]
		if !ok {
			name = hint
			g.names[t] = name
		}
		g.queue = append(g.queue, pending{t, name})
		if strings.Contains(name, ".") {
			return "HostAPI." + name
		}
		return name
	}
	panic("unsupported Swift mapping: " + t.String())
}

// drain writes each queued type depth first: the types a body refers to come
// next, so a method's params and result are followed by what they hold.
func (g *swiftGen) drain() {
	g.bodies = map[string]string{}
	g.order = nil
	g.types = map[string]reflect.Type{}
	owners := map[string]reflect.Type{}
	for len(g.queue) > 0 {
		p := g.queue[0]
		g.queue = g.queue[1:]
		if owner, ok := owners[p.name]; ok && owner != p.t {
			panic("Swift name has two owners: " + p.name)
		}
		owners[p.name] = p.t
		g.types[p.name] = p.t
		if _, done := g.bodies[p.name]; done {
			continue
		}
		rest := g.queue
		g.queue = nil
		g.bodies[p.name] = "" // reserve against recursion
		g.bodies[p.name] = g.body(p.t, p.name)
		g.order = append(g.order, p.name)
		g.queue = append(g.queue, rest...)
	}
}

var (
	enumT  = reflect.TypeFor[rpc.Enum]()
	unionT = reflect.TypeFor[rpc.Union]()
)

// enumValues are a named string type's values when it is an rpc.Enum.
func enumValues(t reflect.Type) ([]string, bool) {
	if t.Kind() != reflect.String || t.Name() == "" || !t.Implements(enumT) {
		return nil, false
	}
	return reflect.Zero(t).Interface().(rpc.Enum).Values(), true
}

func isEnum(t reflect.Type) bool {
	_, ok := enumValues(t)
	return ok
}

func isUnion(t reflect.Type) bool { return t.Kind() == reflect.Struct && t.Implements(unionT) }

// unionCase is one case of a tagged union: its type on the wire, which is
// also its payload's key, and the payload's struct.
type unionCase struct {
	wire string
	t    reflect.Type
}

func unionCases(t reflect.Type) []unionCase {
	var cases []unionCase
	tagged := false
	for _, f := range wiredoc.Fields(t) {
		if f.Name == "type" {
			if f.Type.Kind() != reflect.String {
				panic("union tag must be a string: " + t.String())
			}
			tagged = true
			continue
		}
		if f.Type.Kind() != reflect.Pointer || f.Type.Elem().Kind() != reflect.Struct || !f.Omitted {
			panic("union case must be an omitempty struct pointer: " + t.String() + "." + f.Name)
		}
		cases = append(cases, unionCase{f.Name, f.Type.Elem()})
	}
	if !tagged || len(cases) == 0 {
		panic("union needs a type tag and a case: " + t.String())
	}
	return cases
}

// body is one generated type: an enum, a tagged union or a struct.
func (g *swiftGen) body(t reflect.Type, name string) string {
	if g.props == nil {
		g.props, g.conformances = map[string][]prop{}, map[string]string{}
	}
	switch {
	case isEnum(t):
		g.conformances[name] = "Codable"
		return g.enumBody(t, name)
	case isUnion(t):
		g.conformances[name] = g.conformance(t)
		return g.unionBody(t, name)
	}
	return g.structBody(t, name)
}

// enumBody is a string enum whose unknown case takes a value a newer host
// sends, so a phone never fails to decode one.
func (g *swiftGen) enumBody(t reflect.Type, name string) string {
	values, _ := enumValues(t)
	var b strings.Builder
	fmt.Fprintf(&b, "  public nonisolated enum %s: String, Codable, Hashable, Sendable, CaseIterable {\n", name[strings.LastIndexByte(name, '.')+1:])
	for _, v := range values {
		fmt.Fprintf(&b, "    case %s = %q\n", swiftIdent(v), v)
	}
	b.WriteString("    /// A value this build doesn't know, from a newer host.\n    case unknown = \"\"\n")
	b.WriteString("\n    public init(from decoder: Decoder) throws {\n")
	b.WriteString("      self = Self(rawValue: try decoder.singleValueContainer().decode(String.self)) ?? .unknown\n    }\n")
	b.WriteString("  }\n")
	return b.String()
}

// unionBody is a tagged union as an enum with an associated value per case:
// {"type": case, case: payload} on the wire, and unknown for a case a newer
// host or phone adds.
func (g *swiftGen) unionBody(t reflect.Type, name string) string {
	cases := unionCases(t)
	conformance := g.conformance(t)
	var b strings.Builder
	fmt.Fprintf(&b, "  public nonisolated enum %s: %s, Hashable, Sendable {\n", name[strings.LastIndexByte(name, '.')+1:], conformance)
	refs := make([]string, len(cases))
	for i, c := range cases {
		refs[i] = g.typeRef(c.t, name+pascal(c.wire))
		fmt.Fprintf(&b, "    case %s(%s)\n", swiftIdent(c.wire), refs[i])
	}
	b.WriteString("    /// A case this build doesn't know, by its type.\n    case unknown(String)\n")
	if g.dirs[t]&decodes != 0 || conformance == "Codable" {
		b.WriteString("\n    public init(from decoder: Decoder) throws {\n      let c = try decoder.container(keyedBy: HostKey.self)\n")
		b.WriteString("      switch try c.decode(String.self, forKey: \"type\") {\n")
		for i, c := range cases {
			id := swiftIdent(c.wire)
			fmt.Fprintf(&b, "      case %q: self = .%s(try c.decode(%s.self, forKey: %q))\n", c.wire, strings.Trim(id, "`"), refs[i], c.wire)
		}
		b.WriteString("      case let type: self = .unknown(type)\n      }\n    }\n")
	}
	if g.dirs[t]&encodes != 0 || conformance == "Codable" {
		b.WriteString("\n    public func encode(to encoder: Encoder) throws {\n      var c = encoder.container(keyedBy: HostKey.self)\n      switch self {\n")
		for _, c := range cases {
			id := swiftIdent(c.wire)
			fmt.Fprintf(&b, "      case .%s(let value):\n        try c.encode(%q, forKey: \"type\")\n        try c.encode(value, forKey: %q)\n", strings.Trim(id, "`"), c.wire, c.wire)
		}
		b.WriteString("      case .unknown(let type):\n        try c.encode(type, forKey: \"type\")\n      }\n    }\n")
	}
	b.WriteString("  }\n")
	return b.String()
}

func (g *swiftGen) structBody(t reflect.Type, name string) string {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "-" || !f.IsExported() {
			continue
		}
		if strings.Contains(tag, ",string") || strings.Contains(tag, "omitzero") || (f.Anonymous && f.Type.Kind() == reflect.Pointer) {
			panic("unsupported JSON field: " + t.String() + "." + f.Name)
		}
	}
	fields := wiredoc.Fields(t)
	var b strings.Builder
	fmt.Fprintf(&b, "  public nonisolated struct %s: %s, Hashable, Sendable {\n", name[strings.LastIndexByte(name, '.')+1:], g.conformance(t))
	var props []prop
	used := map[string]bool{}
	for _, f := range fields {
		sw := swiftIdent(f.Name)
		for used[sw] {
			sw += "_"
		}
		used[sw] = true
		ty := g.typeRef(f.Type, name+pascal(f.Name))
		optional := f.Omitted || f.Type.Kind() == reflect.Pointer
		if g.dirs[t]&decodes != 0 {
			optional = optional || f.Nullable
		}
		if optional && !strings.HasSuffix(ty, "?") {
			ty += "?"
		}
		fmt.Fprintf(&b, "    public var %s: %s\n", sw, ty)
		props = append(props, prop{sw, f.Name, ty, optional})
	}
	if g.props == nil {
		g.props, g.conformances = map[string][]prop{}, map[string]string{}
	}
	g.props[name] = props
	g.conformances[name] = g.conformance(t)
	b.WriteString("\n    public init(")
	for i, p := range props {
		if i > 0 {
			b.WriteString(", ")
		}
		fmt.Fprintf(&b, "%s: %s", p.swift, p.ty)
		if p.optional {
			b.WriteString(" = nil")
		}
	}
	b.WriteString(") {\n")
	for _, p := range props {
		fmt.Fprintf(&b, "      self.%s = %s\n", p.swift, p.swift)
	}
	b.WriteString("    }\n")
	if len(props) > 0 {
		// Both are always written out: a synthesized one would key by property name.
		if g.dirs[t]&decodes != 0 || g.conformance(t) == "Codable" {
			b.WriteString("\n    public init(from decoder: Decoder) throws {\n      let c = try decoder.container(keyedBy: HostKey.self)\n")
			for _, p := range props {
				op := "decode"
				ty := p.ty
				if p.optional {
					ty = strings.TrimSuffix(ty, "?")
					op = "decodeIfPresent"
				}
				fmt.Fprintf(&b, "      %s = try c.%s(%s.self, forKey: %q)\n", p.swift, op, ty, p.json)
			}
			b.WriteString("    }\n")
		}
		if g.dirs[t]&encodes != 0 || g.conformance(t) == "Codable" {
			b.WriteString("\n    public func encode(to encoder: Encoder) throws {\n      var c = encoder.container(keyedBy: HostKey.self)\n")
			for _, p := range props {
				if p.optional {
					fmt.Fprintf(&b, "      try c.encodeIfPresent(%s, forKey: %q)\n", p.swift, p.json)
				} else {
					fmt.Fprintf(&b, "      try c.encode(%s, forKey: %q)\n", p.swift, p.json)
				}
			}
			b.WriteString("    }\n")
		}

	}

	b.WriteString("  }\n")
	return b.String()
}

// Names a nested type must not take: keywords, and types the generated code
// itself spells.
var swiftTypeNames = map[string]bool{"Self": true, "Type": true, "Protocol": true, "Any": true,
	"String": true, "Bool": true, "Int": true, "Int64": true, "Double": true, "Data": true,
	"Date": true, "URL": true, "Error": true, "Optional": true, "JSONValue": true}

var swiftKeywords = map[string]bool{"default": true, "case": true, "class": true, "enum": true, "extension": true,
	"func": true, "import": true, "init": true, "let": true, "var": true, "protocol": true, "struct": true,
	"self": true, "Self": true, "static": true, "subscript": true, "switch": true, "where": true, "while": true,
	"return": true, "repeat": true, "in": true, "is": true, "as": true, "operator": true, "private": true,
	"public": true, "internal": true, "for": true, "if": true, "else": true, "do": true, "try": true,
	"throw": true, "throws": true, "catch": true, "break": true, "continue": true, "true": true, "false": true,
	"nil": true, "super": true, "Type": true, "defer": true, "guard": true, "inout": true, "fallthrough": true}

func swiftIdent(jsonName string) string {
	s := upperIDs(pascal(jsonName))
	if rest, ok := strings.CutPrefix(s, "ID"); ok {
		s = "id" + rest
	} else {
		s = lowerFirst(s)
	}
	if s == "self" {
		return "selfValue"
	}
	if s == "" {
		s = "value"
	}
	if unicode.IsDigit(rune(s[0])) {
		s = "_" + s
	}
	if swiftKeywords[s] {
		return "`" + s + "`"
	}
	return s
}

// upperIDs spells the word Id as ID (hostID, chatIDs), as Apple's naming
// guidelines do; Identity and Idle are words of their own and stay.
func upperIDs(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if strings.HasPrefix(s[i:], "Id") && wordEnds(s, i+2) {
			b.WriteString("ID")
			i++
			continue
		}
		if strings.HasPrefix(s[i:], "Ids") && wordEnds(s, i+3) {
			b.WriteString("IDs")
			i += 2
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func wordEnds(s string, i int) bool {
	return i == len(s) || unicode.IsUpper(rune(s[i])) || unicode.IsDigit(rune(s[i]))
}

func pascal(s string) string {
	var b strings.Builder
	up := true
	for _, r := range s {
		if r == '_' || r == '-' || r == '.' || r == ' ' || r == '/' {
			up = true
			continue
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			continue
		}
		if up {
			b.WriteRune(unicode.ToUpper(r))
			up = false
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func lowerFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToLower(s[:1]) + s[1:]
}

// cleanName drops generic brackets: Page[pkg.Item] → PageItem.
func cleanName(n string) string {
	if i := strings.IndexByte(n, '['); i >= 0 {
		inner := n[i+1 : len(n)-1]
		inner = inner[strings.LastIndexByte(inner, '.')+1:]
		return pascal(n[:i]) + pascal(inner)
	}
	return pascal(n)
}

// EventExports names only features using typed subscriptions.
var EventExports = map[string]string{
	"chats.appended": "Chats.Appended", "chats.streaming": "Chats.Streaming",
	"chats.approval": "Chats.Approval", "chats.tool": "Chats.ToolChanged",
	"chats.subagents":         "Chats.Subagents",
	"fs.changed":              "FS.Changed",
	"git.changed":             "Git.Changed",
	"chats.changed":           "Chats.Chat",
	"chats.removed":           "Chats.Removed",
	"chats.attention":         "Chats.Attention",
	"terminals.changed":       "Terminals.Changed",
	"terminals.output":        "Terminals.Output",
	"terminals.exit":          "Terminals.Exit",
	"forward.pipe_data":       "Forward.PipeData",
	"forward.pipe_closed":     "Forward.PipeClosed",
	"host.battery":            "Host.Battery",
	"host.setup_changed":      "Host.SetupChanged",
	"host.name_changed":       "Host.NameChanged",
	"host.options_changed":    "Host.OptionsChanged",
	"hosts.changed":           "Hosts.Changed",
	"browser.request":         "Browser.Request",
	"connect.changed":         "Connect.Changed",
	"mcp.changed":             "MCP.Changed",
	"approvals.changed":       "Approvals.Changed",
	"assistants.changed":      "Assistants.Changed",
	"mcp.sign_in_completed":   "MCP.SignInCompleted",
	"mcp.sign_in_started":     "MCP.SignInStarted",
	"mcp.sign_in_answered":    "MCP.SignInAnswered",
	"tools.accounts_changed":  "Tools.AccountsChanged",
	"tunnels.changed":         "Tunnels.Changed",
	"devices.changed":         "Devices.Changed",
	"pair.completed":          "Pair.Completed",
	"projects.changed":        "Projects.Changed",
	"schedules.changed":       "Schedules.Changed",
	"actions.changed":         "Actions.Changed",
	"apps.changed":            "Apps.Changed",
	"plugins.data":            "Plugins.Data",
	"screens.changed":         "Screens.Changed",
	"screens.view_changed":    "Screens.ViewChanged",
	"screens.desktop_changed": "Screens.DesktopChanged",
	"plugins.logged":          "Plugins.Logged",
}

// eventGenerator generates the exported events' types. Every exported event
// names its types, so a name never depends on the split; include picks the
// events whose types are written, nil taking them all.
func eventGenerator(catalog []hostemit.Event, include func(string) bool) *swiftGen {
	if include == nil {
		include = func(string) bool { return true }
	}
	g := &swiftGen{names: map[reflect.Type]string{}, dirs: map[reflect.Type]int{}}
	found := map[string]bool{}
	for _, ev := range catalog {
		if _, ok := EventExports[ev.Method()]; !ok {
			continue
		}
		typ := reflect.TypeOf(ev)
		g.collect(typ, map[reflect.Type]bool{})
		g.markDir(typ, decodes)
		found[ev.Method()] = true
	}
	for method := range EventExports {
		if !found[method] {
			panic("unknown Swift event export: " + method)
		}
	}
	g.assignNames()
	for _, ev := range catalog {
		if name, ok := EventExports[ev.Method()]; ok {
			g.names[reflect.TypeOf(ev)] = name
			// A row-only event shares its generated shape with method snapshots.
			typ := reflect.TypeOf(ev)
			if typ.NumField() == 1 && typ.Field(0).Anonymous {
				g.names[typ.Field(0).Type] = name
			}
		}
	}
	for _, ev := range catalog {
		if name, ok := EventExports[ev.Method()]; ok && include(ev.Method()) {
			g.typeRef(reflect.TypeOf(ev), name)
		}
	}
	g.drain()
	return g
}

// EventFamilies preserve wire order when a consumer needs several event kinds.
var EventFamilies = map[string]bool{"terminals": true, "forward": true, "chats": true}

// Events is HostContract's HostEvents.swift: every exported event but the full
// app's own (AppMethods). It owns shared snapshot types so a method and its
// push use one shape.
func Events(catalog []hostemit.Event) string {
	g := eventGenerator(catalog, sharedEvent)
	var b strings.Builder
	b.WriteString("// Generated by `go test ./internal/emit -update` in apps/host. Do not edit.\n\nimport Foundation\n")
	names := make([]string, 0, len(g.bodies))
	for name := range g.bodies {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		family, _, _ := strings.Cut(name, ".")
		fmt.Fprintf(&b, "\nextension HostAPI.%s {\n%s}\n", family, g.bodies[name])
	}
	for _, ev := range catalog {
		if name, ok := EventExports[ev.Method()]; ok && sharedEvent(ev.Method()) {
			fmt.Fprintf(&b, "\nextension HostAPI.%s: HostEvent {\n  public static let method = %q\n}\n", name, ev.Method())
		}
	}
	for method := range appOnlyEvents {
		family, _, _ := strings.Cut(method, ".")
		if EventExports[method] == "" {
			panic("app-only Swift event isn't exported: " + method)
		}
		if EventFamilies[family] {
			panic("an ordered event family is HostContract's whole: " + method)
		}
	}
	for _, family := range []string{"terminals", "forward", "chats"} {
		namespace := swiftFamily(family)
		fmt.Fprintf(&b, "\nextension HostAPI.%s {\n  public nonisolated enum Event: HostEventFamily {\n", namespace)
		for _, ev := range catalog {
			if strings.HasPrefix(ev.Method(), family+".") && EventExports[ev.Method()] != "" {
				name := EventExports[ev.Method()]
				_, bare, _ := strings.Cut(ev.Method(), ".")
				fmt.Fprintf(&b, "    case %s(HostAPI.%s)\n", swiftIdent(bare), name)
			}
		}
		fmt.Fprintf(&b, "    public static let family = %q\n", family)
		b.WriteString("    public static func decode(method: String, data: Foundation.Data) throws -> Self? {\n      switch method {\n")
		for _, ev := range catalog {
			if strings.HasPrefix(ev.Method(), family+".") && EventExports[ev.Method()] != "" {
				name := EventExports[ev.Method()]
				_, bare, _ := strings.Cut(ev.Method(), ".")
				fmt.Fprintf(&b, "      case HostAPI.%s.method: return .%s(try JSONDecoder().decode(HostAPI.%s.self, from: data))\n", name, swiftIdent(bare), name)
			}
		}
		b.WriteString("      default: return nil\n      }\n    }\n  }\n}\n")
	}
	return b.String()
}
