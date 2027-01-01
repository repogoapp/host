// Package rpc is the one router every transport dispatches into, so a method
// answers the same over loopback, WebSocket, and the relay.
package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"runtime/debug"
	"sort"
	"strings"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/wirejson"
)

// Scope records which proof the transport accepted: a device signature
// (remote) or the 0600 token only a same-machine process can read (local).
type Scope int

const (
	// ScopeRemote is a device that signed in, over the relay or the loopback socket.
	ScopeRemote Scope = iota

	// ScopeLocal is a caller that read the token out of the 0600 runtime file,
	// which only this user's own processes can do.
	ScopeLocal

	// ScopeToken is an app outside RepoGo signed in to its MCP server: it
	// reaches only what an agent may (Agent is set).
	ScopeToken
)

// Caller is the authenticated identity behind one call. Always established by
// the transport, never read out of a payload.
type Caller struct {
	Device device.ID
	Scope  Scope
	// Route is the option a ScopeRemote caller came in through ("relay",
	// "tailscale" or "lan"), as the listener it reached says, never the caller.
	// Empty for one on this machine's loopback.
	Route string
	// Agent is the chat whose agent calls through RepoGo's MCP, set by the
	// host and never from params; nil for a device.
	Agent *AgentCaller
	// Plugin names the plugin calling through ctx.host, set by the host; such
	// a caller reaches only Tool methods.
	Plugin string
	// PluginRead is a plugin's ctx.host from a method that only reads: it
	// reaches only the Tool methods that read. PluginConfirmed is the user's
	// yes to the plugin call making it. The plugins runtime sets both, never
	// the plugin's params.
	PluginRead, PluginConfirmed bool
	// PluginDevice is the device whose tap started the plugin's call, when
	// one did and it can still be reached; set by the host, like the rest.
	PluginDevice device.ID
}

// AgentCaller is a chat calling through its agent, and what its turn runs
// with: the most a chat it starts or messages may get.
type AgentCaller struct {
	ChatID         string
	PermissionMode string
	Mode           string
	// HostID is the host the chat is on when it isn't this one: an agent on
	// another host calling through hosts.call. ChatID is that host's.
	HostID string
	// Child is a chat another chat's agent started: it may not start or
	// message chats, so delegation stays one level deep.
	Child bool
	// App is the outside app (Connected Apps) the call acts for: the app
	// itself, or a turn it sent. What it may call is that app's grant.
	App string
}

// The router's errors are errkind's roots, so a core package's own sentinel
// matches them by kind: errors.Is(files.ErrNotFound, rpc.ErrNotFound).
var (
	ErrUnsupported   = errors.New("unsupported method")
	ErrInvalidParams = errkind.ErrInvalid
	ErrNotFound      = errkind.ErrNotFound
	ErrDenied        = errkind.ErrDenied
	ErrUnavailable   = errkind.ErrUnavailable

	ErrLocalOnly  = errkind.New(errkind.Denied, "this method can only be called from the host machine")
	ErrPairedOnly = errkind.New(errkind.Denied, "this method can only be called from a paired device")
	ErrToolOnly   = errkind.New(errkind.Denied, "plugins may only call the methods agents and cards can, and mcp.call")
	ErrReadOnly   = errkind.New(errkind.Denied, "a plugin's read can't call a host method that changes data")
	ErrBusy       = errkind.New(errkind.Unavailable, "too many calls in flight; retry")
)

// Ack is the answer of every method that has nothing else to say.
type Ack struct {
	OK bool `json:"ok"`
}

var OK = Ack{OK: true}

// None is the params of a method that takes none.
type None struct{}

// Access is who may reach a method, declared where it is registered.
type Access uint8

const (
	Anyone Access = iota

	// LocalOnly: the caller must be at the machine, however well it authenticated.
	LocalOnly

	// PairedOnly: the method acts for the phone asking, so the machine has no say.
	PairedOnly
)

// Spec is one method as tooling sees it: the docs and the conformance suite
// are generated from these, never from a second list.
type Spec struct {
	Name   string
	Access Access

	// Detached runs on past its caller's disconnect: a push, clone or install
	// cut off halfway leaves worse than one that finishes unobserved.
	Detached bool

	// Unpaired lets a device the host has not paired call it; the pairing code guards it instead.
	Unpaired bool

	// Plugins lets a plugin's ctx.host call it without offering it to agents and cards as a Tool.
	Plugins bool

	// Tool is what a card, a plugin or an agent is told the method does;
	// empty keeps it from all three. Effect and LiveOn only mean something on
	// a Tool method.
	Tool string
	// MCP offers a Tool to agents as an MCP tool: this host's, and another
	// host's through hosts.call. Without it a Tool is for cards and plugins.
	MCP bool
	// MCPOnly requires an active local agent. The caller supplies its own scope.
	MCPOnly bool
	// NotFromChild refuses an MCP tool to a chat another chat's agent started.
	NotFromChild bool
	// NotFromApp refuses an MCP tool to an outside app and its chats: one
	// that runs later with nobody's grant, such as a saved schedule.
	NotFromApp bool
	// NotRemote refuses an MCP tool to another host's agent, for a method
	// that would read its chat ID as one on this host.
	NotRemote bool
	// Unlisted keeps an MCP tool working by name but off the list agents
	// are offered, for the sessions and apps that already know it.
	Unlisted bool
	// Hidden are params agents aren't shown: a device's, or a second way to say one.
	Hidden []string

	Effect Effect
	// LiveOn is the events after which a Read may answer differently, so a
	// card showing it reloads.
	LiveOn []string

	Params, Result reflect.Type
}

// Effect is whether a Tool method only reads, which decides where a card may
// call it: a Read feeds a card's Data, a Write runs only from a tap.
type Effect uint8

const (
	NoEffect Effect = iota
	Reads
	Writes
)

func (e Effect) String() string {
	switch e {
	case Reads:
		return "read"
	case Writes:
		return "write"
	}
	return "none"
}

type Option func(*Spec)

var (
	Local    Option = func(s *Spec) { s.Access = LocalOnly }
	Paired   Option = func(s *Spec) { s.Access = PairedOnly }
	Detached Option = func(s *Spec) { s.Detached = true }
	Unpaired Option = func(s *Spec) { s.Unpaired = true }
	Plugins  Option = func(s *Spec) { s.Plugins = true }

	MCP          Option = func(s *Spec) { s.MCP = true }
	MCPOnly      Option = func(s *Spec) { s.MCPOnly = true }
	NotFromChild Option = func(s *Spec) { s.NotFromChild = true }
	NotFromApp   Option = func(s *Spec) { s.NotFromApp = true }
	NotRemote    Option = func(s *Spec) { s.NotRemote = true }
	Unlisted     Option = func(s *Spec) { s.Unlisted = true }

	Read  Option = func(s *Spec) { s.Effect = Reads }
	Write Option = func(s *Spec) { s.Effect = Writes }
)

// Tool offers a method to agents (the repogo MCP) and to plugins (ctx.host).
func Tool(description string) Option { return func(s *Spec) { s.Tool = description } }

// Hide leaves params out of what agents are shown of a Tool.
func Hide(params ...string) Option { return func(s *Spec) { s.Hidden = params } }

// LiveOn names the events that change a Read's answer.
func LiveOn(events ...string) Option { return func(s *Spec) { s.LiveOn = events } }

// check refuses a Tool the agents and cards could not call safely. Agents and
// cards act for the user at the machine and on the phone at once, so a method
// limited to one of them is not a Tool.
func (s Spec) check() {
	switch {
	case s.Tool == "" && (s.Effect != NoEffect || len(s.LiveOn) > 0):
		panic("rpc: " + s.Name + " has Read, Write or LiveOn without Tool")
	case s.Tool != "" && s.Effect == NoEffect:
		panic("rpc: Tool " + s.Name + " needs Read or Write")
	case s.Tool != "" && s.Access != Anyone:
		panic("rpc: Tool " + s.Name + " is limited to local or paired callers")
	case len(s.LiveOn) > 0 && s.Effect != Reads:
		panic("rpc: " + s.Name + " is LiveOn but not a Read")
	case s.MCPOnly && (!s.MCP || !s.NotFromApp || !s.NotRemote || s.Plugins):
		panic("rpc: " + s.Name + " needs a local agent")
	case s.MCP && s.Tool == "":
		panic("rpc: " + s.Name + " is MCP without Tool")
	case (s.NotFromChild || s.NotFromApp || s.NotRemote || s.Unlisted) && !s.MCP:
		panic("rpc: " + s.Name + " has an agent rule without MCP")
	}
}

// errChild is the refusal a chat another chat started gets.
var errChild = errkind.New(errkind.Denied, "another chat started this one, so it can't start or message chats")

// allows is the one place that says who may call a method; every surface
// reaches the router, so none keeps a list of its own. The host sets the
// caller's Agent and Plugin, never params.
func (s Spec) allows(c Caller) error {
	agent := c.Agent
	switch {
	case s.MCPOnly && (c.Scope != ScopeLocal || agent == nil || agent.ChatID == "" || c.Plugin != ""):
		return errkind.ErrDenied
	// Token callers cannot impersonate a device or a plugin.
	case c.Scope == ScopeToken && (agent == nil || c.Plugin != ""):
		return errkind.New(errkind.Denied, "a token reaches only RepoGo's MCP tools")
	case s.Access == LocalOnly && c.Scope != ScopeLocal:
		return fmt.Errorf("%w: %s", ErrLocalOnly, s.Name)
	case s.Access == PairedOnly && c.Scope != ScopeRemote:
		return fmt.Errorf("%w: %s", ErrPairedOnly, s.Name)
	case c.Plugin != "" && s.Tool == "" && !s.Plugins:
		return fmt.Errorf("%w: %s", ErrToolOnly, s.Name)
	case c.Plugin != "" && c.PluginRead && s.Effect == Writes:
		return fmt.Errorf("%w: %s", ErrReadOnly, s.Name)
	case agent != nil && !s.MCP:
		return errkind.New(errkind.Invalid, s.Name+" isn't a tool agents may call")
	case agent != nil && agent.Child && s.NotFromChild:
		return errChild
	case agent != nil && agent.App != "" && s.NotFromApp:
		return errkind.New(errkind.Denied, s.Name+" isn't available to outside apps")
	case agent != nil && agent.HostID != "" && s.NotRemote:
		return errkind.New(errkind.Unavailable, s.Name+" from another host isn't supported yet")
	}
	return nil
}

type handler func(context.Context, Caller, json.RawMessage) (any, error)

type method struct {
	Spec
	fn handler
	// order is when Add saw it; Specs lists a family in this order.
	order int
}

type Router struct {
	methods map[string]method
	log     *slog.Logger
}

func New(log *slog.Logger) *Router { return &Router{methods: map[string]method{}, log: log} }

// Add registers name, `family.method`, with its params and result read off
// fn's signature. A duplicate is a wiring bug and panics.
func Add[P, R any](r *Router, name string, fn func(context.Context, Caller, P) (R, error), opts ...Option) {
	if _, exists := r.methods[name]; exists {
		panic("rpc: duplicate method " + name)
	}
	spec := Spec{Name: name, Params: reflect.TypeFor[P](), Result: reflect.TypeFor[R]()}
	for _, opt := range opts {
		opt(&spec)
	}
	spec.check()
	r.methods[name] = method{Spec: spec, order: len(r.methods), fn: func(ctx context.Context, c Caller, raw json.RawMessage) (any, error) {
		var p P
		if err := jsonrpc.Into(raw, &p); err != nil {
			return nil, fmt.Errorf("%w: %s", ErrInvalidParams, err)
		}
		return fn(ctx, c, p)
	}}
}

// Specs is the whole vocabulary: families by name, and each family's methods
// in the order its Register adds them, so generated files read like Register.
func (r *Router) Specs() []Spec {
	methods := make([]method, 0, len(r.methods))
	for _, m := range r.methods {
		methods = append(methods, m)
	}
	sort.Slice(methods, func(i, j int) bool {
		a, b := family(methods[i].Name), family(methods[j].Name)
		if a != b {
			return a < b
		}
		return methods[i].order < methods[j].order
	})
	out := make([]Spec, 0, len(methods))
	for _, m := range methods {
		out = append(out, m.Spec)
	}
	return out
}

// family is a method's name up to its last dot: `env.sources` for `env.sources.list`.
func family(name string) string {
	return name[:max(strings.LastIndexByte(name, '.'), 0)]
}

// Names is Specs' names; the conformance suite walks it.
func (r *Router) Names() []string {
	out := make([]string, 0, len(r.methods))
	for _, s := range r.Specs() {
		out = append(out, s.Name)
	}
	return out
}

// Unpaired reports whether a device the host has not paired may call name.
func (r *Router) Unpaired(name string) bool { return r.methods[name].Unpaired }

// Call dispatches one method. ctx ends when the caller goes away, except for a
// Detached method.
func (r *Router) Call(ctx context.Context, c Caller, name string, params json.RawMessage) (_ json.RawMessage, err error) {
	m, ok := r.methods[name]
	if !ok {
		return nil, fmt.Errorf("%w %s", ErrUnsupported, name)
	}
	if err := m.allows(c); err != nil {
		return nil, err
	}
	if m.Detached {
		ctx = context.WithoutCancel(ctx)
	}
	// One handler's bug answers its caller; it must not take the host down.
	defer func() {
		if p := recover(); p != nil {
			r.log.Error("rpc: handler panicked", "method", name, "panic", p, "stack", string(debug.Stack()))
			err = fmt.Errorf("%s failed: %v", name, p)
		}
	}()
	out, err := m.fn(ctx, c, params)
	if err != nil {
		return nil, err
	}
	b, err := wirejson.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("encode result of %s: %w", name, err)
	}
	return b, nil
}

// Dispatch answers one inbound message; a notification gets no reply, not even
// an error.
func (r *Router) Dispatch(ctx context.Context, c Caller, m *jsonrpc.Message) *jsonrpc.Message {
	if !m.IsRequest() {
		return nil
	}
	out, err := r.Call(ctx, c, m.Method, m.Params)
	if err != nil {
		fail := jsonrpc.Fail(m.ID, Code(err), err.Error())
		var withData ErrorData
		if errors.As(err, &withData) {
			if data, merr := wirejson.Marshal(withData.ErrorData()); merr == nil {
				fail.Error.Data = data
			}
		}
		return fail
	}
	return &jsonrpc.Message{JSONRPC: jsonrpc.Version, ID: m.ID, Result: out}
}

// Code maps a handler error onto the wire, once, for every transport.
func Code(err error) int {
	if errors.Is(err, ErrUnsupported) {
		return jsonrpc.CodeMethodNotFound
	}
	switch errkind.Of(err) {
	case errkind.Invalid:
		return jsonrpc.CodeInvalidParams
	case errkind.NotFound:
		return jsonrpc.CodeNotFound
	case errkind.Denied:
		return jsonrpc.CodeDenied
	case errkind.Unavailable:
		return jsonrpc.CodeUnavailable
	}
	return jsonrpc.CodeInternal
}

// MaxInflight bounds one connection's concurrent calls: enough that a slow
// call never holds up the next, few enough that a flood cannot exhaust the host.
const MaxInflight = 32

// Inflight is one connection's call slots. Every transport serves calls the
// same way: each on its own goroutine, refused as busy past the bound.
type Inflight chan struct{}

func NewInflight() Inflight { return make(Inflight, MaxInflight) }

// Go runs fn on its own goroutine, or reports false when every slot is taken.
func (f Inflight) Go(fn func()) bool {
	select {
	case f <- struct{}{}:
	default:
		return false
	}
	go func() {
		defer func() { <-f }()
		fn()
	}()
	return true
}

// Busy is the reply to a request refused for want of a slot; nil for a
// notification, which gets no reply.
func Busy(m *jsonrpc.Message) *jsonrpc.Message {
	if !m.IsRequest() {
		return nil
	}
	return jsonrpc.Fail(m.ID, Code(ErrBusy), ErrBusy.Error())
}

// Encode is a reply's bytes. One that cannot be encoded, too large most often,
// becomes an error reply: silence would cost the caller its whole timeout.
func (r *Router) Encode(reply *jsonrpc.Message) ([]byte, error) {
	b, err := jsonrpc.Encode(reply)
	if err != nil {
		r.log.Error("rpc: encode reply", "err", err)
		return jsonrpc.Encode(jsonrpc.Fail(reply.ID, jsonrpc.CodeInternal, err.Error()))
	}
	return b, nil
}
