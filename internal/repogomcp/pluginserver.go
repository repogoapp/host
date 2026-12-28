package repogomcp

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/plugins"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/tunnelwire"
)

// ServePlugin is plugin's own MCP server, for an app outside RepoGo let in to
// that plugin only: each of its methods a tool, called as plugin_call calls
// them. Not found unless the plugin serves itself (`mcp` in definePlugin).
func (s *Server) ServePlugin(w http.ResponseWriter, r *http.Request, plugin string) {
	path := tunnelwire.MCPPluginPath(plugin)
	secret, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	tok, ok := s.cfg.Tokens.Check(secret)
	// The token first, the same for every plugin. Which plugins serve
	// themselves isn't secret: their discovery documents answer without one.
	if !ok || tok.Scope != pluginScope(plugin) {
		s.cfg.Tokens.unauthorized(w, path, secret)
		return
	}
	detail, err := s.cfg.Plugins.Detail(r.Context(), "", plugin)
	if err != nil || !detail.MCP {
		http.NotFound(w, r)
		return
	}
	// An app here is in no project, so what needs one could only fail.
	detail.Methods = slices.DeleteFunc(detail.Methods, func(m plugins.DetailMethod) bool { return m.Project == "required" })
	serveRPC(w, r, func(ctx context.Context, req rpcRequest) (any, *jsonrpc.Error) {
		return s.handlePlugin(ctx, tok, detail, req)
	})
}

func (s *Server) handlePlugin(ctx context.Context, tok store.MCPToken, detail plugins.Detail, req rpcRequest) (any, *jsonrpc.Error) {
	switch req.Method {
	case "initialize":
		instructions := detail.MCPInstructions
		if instructions == "" {
			instructions = detail.Description
		}
		return initialized(req, instructions), nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		tools := make([]tool, 0, len(detail.Methods))
		for _, m := range detail.Methods {
			if grants(tok.Tools).allows(m.Name) {
				tools = append(tools, pluginMethodTool(detail.Name, m))
			}
		}
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		name, args, rpcErr := toolCall(req)
		if rpcErr != nil {
			return nil, rpcErr
		}
		method, ok := pluginMethodNamed(detail, name)
		if !ok {
			return failed("unknown tool: " + name), nil
		}
		if !grants(tok.Tools).allows(method) {
			return switchedOff(method), nil
		}
		if len(args) == 0 {
			args = json.RawMessage("{}")
		}
		call, _ := json.Marshal(map[string]any{"method": method, "input": args})
		return pluginsTools(s.cfg.Plugins, s.externalTurn(ctx, tok), pluginCallTool.Name, call), nil
	}
	return nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "method not found: " + req.Method}
}

// pluginMethodTool is a plugin method as an MCP tool: named without its
// plugin, dots as underscores (tasks.list is tasks_list), its input schema
// as is, and its effect as the hints an app asks by. The hints only advise;
// an approve is still enforced by the call.
func pluginMethodTool(plugin string, m plugins.DetailMethod) tool {
	t := tool{
		Name:        strings.ReplaceAll(strings.TrimPrefix(m.Name, plugin+"."), ".", "_"),
		Description: m.Description,
		Annotations: &annotations{},
	}
	// Said up front, so the app tells the user to watch their phone rather
	// than finding out from the call.
	if m.Approve != "" {
		t.Description = strings.TrimSpace(t.Description + " Asks the user in RepoGo, on their phone, before it runs: \"" + m.Approve + "\"")
	}
	_ = json.Unmarshal(m.InputSchema, &t.InputSchema)
	if t.InputSchema == nil {
		t.InputSchema = map[string]any{"type": "object"}
	}
	// MCP reads an unset destructiveHint as true, so a write says false; one
	// that asks first counts as destructive, whatever its effect.
	destructive := m.Effect == "destructive" || m.Approve != ""
	switch m.Effect {
	case "read":
		t.Annotations.ReadOnlyHint = true
	default:
		t.Annotations.DestructiveHint = &destructive
	}
	return t
}

// pluginMethodNamed is the method a tool name stands for, as tools/list named it.
func pluginMethodNamed(detail plugins.Detail, toolName string) (string, bool) {
	for _, m := range detail.Methods {
		if pluginMethodTool(detail.Name, m).Name == toolName {
			return m.Name, true
		}
	}
	return "", false
}
