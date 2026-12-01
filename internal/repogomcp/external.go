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
	return rpc.Caller{Scope: rpc.ScopeToken, Agent: &rpc.AgentCaller{PermissionMode: tok.PermissionMode}}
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
		return map[string]any{"tools": s.externalTools(tok)}, nil
	case "tools/call":
		name, args, rpcErr := toolCall(req)
		if rpcErr != nil {
			return nil, rpcErr
		}
		return s.callExternal(ctx, tok, name, args), nil
	}
	return nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "method not found: " + req.Method}
}

// externalTools is what tok's switches leave on: the plugin tools while a
// plugin is, and the host argument while the other environments are.
func (s *Server) externalTools(tok store.MCPToken) []tool {
	g := grants(tok.Tools)
	tools := []tool{}
	if s.withPlugins() && g.anyPlugin() {
		tools = append(tools, pluginsTool, pluginCallTool)
	}
	if s.router() != nil {
		for _, t := range hostToolList(false, s.hosts() != nil && g.allows(grantHosts)) {
			if def, _ := hostTool(t.Name); externalOffers(tok, t.Name) && g.allowsMethod(def.Method) {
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

func (s *Server) callExternal(ctx context.Context, tok store.MCPToken, name string, args json.RawMessage) toolResult {
	g := grants(tok.Tools)
	switch name {
	case pluginsTool.Name, pluginCallTool.Name:
		if s.withPlugins() {
			switch plugin, named := pluginNamed(name, args); {
			case named && !g.allows(pluginGrant(plugin)):
				return switchedOff("the " + plugin + " plugin")
			case !named && !g.all():
				return s.outsidePluginList(ctx, g)
			}
			return pluginsTools(s.cfg.Plugins, s.externalTurn(ctx, tok), name, args)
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
		if host != "" && host != s.selfID() && !g.allows(grantHosts) {
			return switchedOff("other environments")
		}
		if host != "" && host != s.selfID() {
			// Another environment the user switched on, as an agent reaches it,
			// at the app's mode.
			if def.NotRemote {
				return failed("RepoGo " + def.Method + ": this tool runs only on the environment the app connected to, not " + host)
			}
			return s.forward(s.externalTurn(ctx, tok), false, def, host, rest)
		}
		out, err := runHostTool(ctx, s.router(), externalCaller(tok), def, rest)
		if err != nil {
			return failed("RepoGo " + def.Method + ": " + err.Error())
		}
		return hostResult(g.keepPlugins(def.Method, out))
	}
	return failed("unknown tool: " + name)
}
