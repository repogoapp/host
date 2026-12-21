package repogomcp

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/approvals"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/store"
)

const externalInstructions = "RepoGo's own tools, on the environment the user reached through RepoGo."

// externalCaller is a signed-in app's: the chats it starts or messages get
// at most its permission mode, and the router keeps it to agents' tools.
func externalCaller(tok store.MCPToken) rpc.Caller {
	return rpc.Caller{Scope: rpc.ScopeToken, Agent: &rpc.AgentCaller{PermissionMode: tok.PermissionMode, App: tok.ID}}
}

// ServeExternal is the server for an app outside RepoGo, on the environment's
// public address, signed in through oauth.go. It offers what an agent gets
// that needs no chat behind it: not the browser, which drives the phone that
// sent a turn, nor a project's own MCP servers.
func (s *Server) ServeExternal(w http.ResponseWriter, r *http.Request) {
	secret, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	tok, ok := s.cfg.Tokens.Check(secret)
	// An app let in to one plugin reaches that plugin's server only.
	if !ok || tok.Scope != "" {
		s.cfg.Tokens.unauthorized(w, Path, secret)
		return
	}
	serveRPC(w, r, func(ctx context.Context, req rpcRequest) (any, *jsonrpc.Error) {
		return s.handleExternal(ctx, tok, req)
	})
}

func (s *Server) handleExternal(ctx context.Context, tok store.MCPToken, req rpcRequest) (any, *jsonrpc.Error) {
	switch req.Method {
	case "initialize":
		return initialized(req, s.toolInstructions(externalInstructions, false)), nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		return map[string]any{"tools": s.appTools(tok, false)}, nil
	case "tools/call":
		name, args, rpcErr := toolCall(req)
		if rpcErr != nil {
			return nil, rpcErr
		}
		return s.callApp(tok, s.externalTurn(ctx, tok), externalCaller(tok), false, name, args), nil
	}
	return nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "method not found: " + req.Method}
}

// appTools is what tok's switches leave on, for the app itself and for its
// chats (child for one another chat started): the plugin tools while a
// plugin is, and the host argument while the other environments are.
func (s *Server) appTools(tok store.MCPToken, child bool) []tool {
	g := grants(tok.Tools)
	tools := []tool{}
	if s.withPlugins() && g.anyPlugin() {
		tools = append(tools, pluginsTool, pluginCallTool)
	}
	if s.router() != nil {
		for _, t := range hostToolList(child, s.hosts() != nil && g.allows(grantHosts)) {
			if def, _ := hostTool(t.Name); externalOffers(tok, t.Name) && g.allowsMethod(def.Method) && !def.NotFromApp {
				tools = append(tools, t)
			}
		}
	}
	return tools
}

// externalOffers reports whether tok gets a host tool.
func externalOffers(tok store.MCPToken, name string) bool {
	return offeredAt(agent.PermissionMode(tok.PermissionMode), name)
}

// offeredAt reports whether an app at mode gets a host tool. A new plugin
// runs any code it likes, so only an app allowed full access may write one.
func offeredAt(mode agent.PermissionMode, name string) bool {
	return name != "plugins_create" || mode == agent.PermissionFullAccess
}

// outsideChat starts the chat id an outside app's calls carry, so another
// environment's log names the app.
const outsideChat = "outside-app-"

// outsideApproveWait is how long an outside app's call waits on the phone:
// under the 60 s the gateway gives the host to answer, and an MCP app a tool.
const outsideApproveWait = 50 * time.Second

// externalTurn stands in for the chat an agent's call runs for. With no chat
// to ask in, a plugin method that asks first asks on the user's phones.
func (s *Server) externalTurn(ctx context.Context, tok store.MCPToken) agent.RunningTurn {
	return agent.RunningTurn{
		Ctx: ctx, ChatID: outsideChat + tok.ID, Cwd: s.cfg.Home, OutsideApp: true,
		Config: agent.TurnConfig{PermissionMode: agent.PermissionMode(tok.PermissionMode)},
		Ask: func(ctx context.Context, a agent.Approval) (json.RawMessage, error) {
			return s.askPhone(ctx, tok, a)
		},
	}
}

// askPhone puts a plugin method's question on the user's phones and answers
// the way plugins.go's approve reads a chat's: the picked option, or an error.
func (s *Server) askPhone(ctx context.Context, tok store.MCPToken, a agent.Approval) (json.RawMessage, error) {
	var call struct {
		Method string          `json:"method"`
		Input  json.RawMessage `json:"input"`
	}
	_ = json.Unmarshal(a.Input, &call)
	plugin, _, _ := strings.Cut(call.Method, ".")
	switch s.cfg.Approvals.Ask(ctx, approvals.Approval{
		Title: a.Title, Asker: tok.Name, Plugin: plugin, Method: call.Method, Input: orEmpty(call.Input), From: tok.ID,
	}, outsideApproveWait) {
	case approvals.Allowed:
		return mustJSON(approveYesID), nil
	case approvals.Denied:
		return mustJSON(approveNoID), nil
	case approvals.Expired:
		return nil, context.DeadlineExceeded
	case approvals.Busy:
		return nil, errApprovalsBusy
	default:
		return nil, context.Canceled
	}
}

// appCaller is a call from a turn tok sent: that chat's agent, acting for the app.
func appCaller(tok store.MCPToken, turn agent.RunningTurn, child bool) rpc.Caller {
	return rpc.Caller{Device: turn.Device, Scope: rpc.ScopeLocal, Agent: &rpc.AgentCaller{
		ChatID: turn.ChatID, PermissionMode: string(turn.Config.PermissionMode), Mode: turn.Config.Mode, Child: child, App: tok.ID,
	}}
}

// callApp runs a tool for an outside app: its own call (the external turn and
// caller), or one from a turn it sent into a chat (that turn and its caller).
// Both go through this one body, so they never drift apart: tok's grant, the
// question a tool asks first, and no other environment's chats, whose host
// can't tell the app's chats from the user's.
func (s *Server) callApp(tok store.MCPToken, turn agent.RunningTurn, caller rpc.Caller, child bool, name string, args json.RawMessage) toolResult {
	g := grants(tok.Tools)
	switch name {
	case pluginsTool.Name, pluginCallTool.Name:
		if s.withPlugins() {
			switch plugin, named := pluginNamed(name, args); {
			case named && !g.allows(pluginGrant(plugin)):
				return switchedOff("the " + plugin + " plugin")
			case !named && !g.all():
				return s.outsidePluginList(turn.Ctx, g)
			}
			return pluginsTools(s.cfg.Plugins, turn, name, args)
		}
	}
	if def, ok := hostTool(name); ok && s.router() != nil && externalOffers(tok, name) {
		if !g.allowsMethod(def.Method) {
			return switchedOff(def.Method)
		}
		host, rest, err := splitHost(args)
		if err != nil {
			return failed("RepoGo " + def.Method + ": host must be an id from hosts_list")
		}
		if refused, ok := askFirst(turn, def, rest); !ok {
			return refused
		}
		if host != "" && host != s.selfID() {
			switch {
			case !g.allows(grantHosts):
				return switchedOff("other environments")
			case def.NotRemote || strings.HasPrefix(def.Method, "chats."):
				return failed("RepoGo " + def.Method + ": an outside app reaches chats only on the environment it connected to, not " + host)
			}
			// Another environment the user switched on, as an agent reaches it, at the app's mode.
			return s.forward(turn, child, def, host, rest)
		}
		out, err := runHostTool(turn.Ctx, s.router(), caller, def, rest)
		if err != nil {
			return failed("RepoGo " + def.Method + ": " + err.Error())
		}
		return hostResult(g.keepPlugins(def.Method, out))
	}
	return failed("unknown tool: " + name)
}
