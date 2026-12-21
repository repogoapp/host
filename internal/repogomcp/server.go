// Package repogomcp is RepoGo's own MCP server, served by the host on the
// user's machine to the agents it runs. Its tools act for the turn that calls
// them, so each agent session gets an entry with its own bearer, and a call
// finds its turn through it.
package repogomcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/approvals"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/mcp"
	"github.com/repogoapp/host/internal/plugins"
	"github.com/repogoapp/host/internal/remotehost"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/tunnelwire"
)

// Path is where the host's loopback server mounts the handler, and where the
// environment's public address answers outside apps.
const Path = tunnelwire.MCPPath

// JSON-RPC's own code for a body that is not JSON; the host's catalog has no use for it.
const codeParseError = -32700

// The MCP revisions this server speaks; a client asking for another gets the newest.
var protocols = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

const instructions = "RepoGo's own tools. `browser` drives the browser in the RepoGo app " +
	"on the phone that sent this turn."

type Config struct {
	// URL is the handler's address on the loopback server, known once it listens.
	URL func() string
	// On reports whether the server is on for a folder; the host switches it for the whole environment.
	On      func(cwd string) bool
	Browser *Browser
	// Plugins runs project plugins; a host without the SDK offers no plugin tools.
	Plugins *plugins.Service
	// MCP is the servers the user connected, opened after this server; a project
	// with some switched on gets mcp_tools.
	MCP func() *mcp.Service
	// Router serves the host's own methods marked rpc.Tool; it is built after
	// this server, and nil leaves those tools out.
	Router func() *rpc.Router
	// Hosts is the other environments a host tool can run on (forward.go),
	// built after this server; nil keeps every call here.
	Hosts func() *remotehost.Service
	// HostID is this host's id, sent as the calling host, and a host argument
	// naming it runs here.
	HostID func() string
	// Tokens are what an app outside RepoGo calls ServeExternal with.
	Tokens *Tokens
	// Approvals asks the user, on their phones, before an outside app's call
	// to a plugin method that asks first.
	Approvals *approvals.Service
	// Home is where an outside app's plugin calls run, as a cron's do.
	Home string
	Log  *slog.Logger
}

type Server struct {
	cfg Config

	mu       sync.Mutex
	sessions map[string]attached
}

// attached is one session, the folder it was opened in and whether another
// chat's agent started it, which decide its tool list before any turn runs.
type attached struct {
	session agent.ToolSession
	cwd     string
	child   bool
}

func New(cfg Config) *Server {
	return &Server{cfg: cfg, sessions: map[string]attached{}}
}

func (s *Server) On(cwd string) bool { return s.cfg.On(cwd) }

// Attach mints the bearer that names one session. It never leaves this
// machine: the agent process gets it as a header, and it dies with the session.
func (s *Server) Attach(session agent.ToolSession, req agent.TurnRequest, token string) (agent.MCPServer, func()) {
	if token == "" {
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		token = hex.EncodeToString(b)
	}
	s.mu.Lock()
	s.sessions[token] = attached{session: session, cwd: req.Cwd, child: req.Parent != ""}
	s.mu.Unlock()
	entry := agent.MCPServer{
		Type: "http", Name: agent.ToolsServer, URL: s.cfg.URL(),
		Headers: []agent.Header{{Name: "Authorization", Value: "Bearer " + token}},
	}
	return entry, func() {
		s.mu.Lock()
		delete(s.sessions, token)
		s.mu.Unlock()
	}
}

func (s *Server) session(r *http.Request) (attached, bool) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || token == "" {
		return attached{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[token]
	return session, ok
}

type rpcRequest struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

// ServeHTTP is Streamable HTTP without a stream: every request is answered
// with one JSON body, which the transport allows and every client accepts.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	session, ok := s.session(r)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	serveRPC(w, r, func(ctx context.Context, req rpcRequest) (any, *jsonrpc.Error) {
		return s.handle(ctx, session, req)
	})
}

// serveRPC reads one JSON-RPC request from r and writes handle's answer.
func serveRPC(w http.ResponseWriter, r *http.Request, handle func(context.Context, rpcRequest) (any, *jsonrpc.Error)) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, jsonrpc.MaxMessageBytes))
	if err != nil {
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		writeRPC(w, nil, nil, &jsonrpc.Error{Code: codeParseError, Message: "parse error"})
		return
	}
	// A notification or a response to us: nothing to answer.
	if len(req.ID) == 0 || req.Method == "" {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	result, rpcErr := handle(r.Context(), req)
	writeRPC(w, req.ID, result, rpcErr)
}

// withPlugins reports whether a session gets the plugin tools: on a host that
// runs plugins, in every project, so an agent can build a project's first one.
func (s *Server) withPlugins() bool {
	return s.cfg.Plugins.On()
}

func (s *Server) handle(ctx context.Context, session attached, req rpcRequest) (any, *jsonrpc.Error) {
	switch req.Method {
	case "initialize":
		return initialized(req, s.instructions(session.cwd)), nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		// A turn an outside app sent lists what that app may call.
		if turn, ok := session.session.Running(); ok && turn.App != "" {
			tok, err := s.cfg.Tokens.get(turn.App)
			if err != nil {
				return map[string]any{"tools": []tool{}}, nil
			}
			return map[string]any{"tools": s.appTools(tok, session.child)}, nil
		}
		tools := []tool{browserTool}
		if s.withPlugins() {
			tools = append(tools, pluginsTool, pluginCallTool)
		}
		if s.withMCP(session.cwd) {
			tools = append(tools, mcpToolsTool)
		}
		if s.router() != nil {
			tools = append(tools, hostToolList(session.child, s.hosts() != nil)...)
		}
		return map[string]any{"tools": tools}, nil
	case "tools/call":
		name, args, rpcErr := toolCall(req)
		if rpcErr != nil {
			return nil, rpcErr
		}
		return s.call(ctx, session, name, args), nil
	}
	return nil, &jsonrpc.Error{Code: jsonrpc.CodeMethodNotFound, Message: "method not found: " + req.Method}
}

// toolCall reads a tools/call request: the tool's name and its arguments.
func toolCall(req rpcRequest) (string, json.RawMessage, *jsonrpc.Error) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil {
		return "", nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "invalid params"}
	}
	return p.Name, p.Arguments, nil
}

// initialized answers initialize in the client's MCP revision, or the newest.
func initialized(req rpcRequest, instructions string) map[string]any {
	var p struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(req.Params, &p)
	version := protocols[0]
	if slices.Contains(protocols, p.ProtocolVersion) {
		version = p.ProtocolVersion
	}
	return map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
		"serverInfo":      map[string]any{"name": agent.ToolsServer, "version": "2"},
		"instructions":    instructions,
	}
}

// instructions is what an agent in cwd is told of its tools.
func (s *Server) instructions(cwd string) string {
	return s.toolInstructions(instructions, s.withMCP(cwd))
}

// toolInstructions is base and a line for each kind of tool a session gets.
func (s *Server) toolInstructions(base string, withMCP bool) string {
	out := base
	if s.withPlugins() {
		out += pluginsInstructions
	}
	if withMCP {
		out += mcpToolsInstructions
	}
	if s.router() != nil {
		out += hostToolsInstructions
		if s.hosts() != nil {
			out += forwardInstructions
		}
	}
	return out
}

// call runs a tool for the session's current turn. Failures are results, not
// protocol errors, so the agent reads them and can react.
func (s *Server) call(ctx context.Context, session attached, name string, args json.RawMessage) toolResult {
	turn, ok := session.session.Running()
	if !ok {
		return failed("RepoGo: no turn is running in this chat")
	}
	// A session keeps its entry until its next turn, so switching the server
	// off must also stop calls from the turn already running.
	if !s.cfg.On(turn.Cwd) {
		return failed("RepoGo's tools are switched off on this environment")
	}
	// Bounded by both the turn and the agent's request: a stopped turn or a
	// dropped call stops waiting on the phone.
	callCtx, cancel := context.WithCancel(turn.Ctx)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	turn.Ctx = callCtx

	// The turn's sender decides: a turn an outside app sent runs within that
	// app's grant, read now, so a revoke or a narrower grant holds mid-turn.
	if turn.App != "" {
		tok, err := s.cfg.Tokens.get(turn.App)
		if err != nil {
			return failed("RepoGo: an outside app sent this turn, and that app was removed or Connected Apps is off, so its tools are too")
		}
		return s.callApp(tok, turn, appCaller(tok, turn, session.child || turn.Parent != ""), session.child || turn.Parent != "", name, args)
	}

	switch name {
	case browserTool.Name:
		return s.cfg.Browser.Tool(turn, args)
	case pluginsTool.Name, pluginCallTool.Name:
		if s.withPlugins() {
			return pluginsTools(s.cfg.Plugins, turn, name, args)
		}
	case mcpToolsTool.Name:
		return mcpTools(s.cfg.MCP(), turn)
	}
	if def, ok := hostTool(name); ok && s.router() != nil {
		child := session.child || turn.Parent != ""
		host, rest, err := splitHost(args)
		if err != nil {
			return failed("RepoGo " + def.Method + ": host must be an id from hosts_list")
		}
		// Asked here, where the chat is, before it's sent on to another host.
		if refused, ok := askFirst(turn, def, rest); !ok {
			return refused
		}
		if host != "" && host != s.selfID() {
			// Never quietly here instead: the agent named another machine.
			if def.NotRemote {
				return failed("RepoGo " + def.Method + ": this tool runs only on the environment the chat is on, not " + host)
			}
			return s.forward(turn, child, def, host, rest)
		}
		return callHost(s.router(), turn, child, def, rest)
	}
	return failed("unknown tool: " + name)
}

// selfID is this host's id; "" before the host has one.
func (s *Server) selfID() string {
	if s.cfg.HostID == nil {
		return ""
	}
	return s.cfg.HostID()
}

func (s *Server) hosts() *remotehost.Service {
	if s.cfg.Hosts == nil {
		return nil
	}
	return s.cfg.Hosts()
}

func (s *Server) router() *rpc.Router {
	if s.cfg.Router == nil {
		return nil
	}
	return s.cfg.Router()
}

type tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	Annotations *annotations   `json:"annotations,omitempty"`
}

// annotations are MCP's hints about a tool; a client may skip asking before a read.
type annotations struct {
	ReadOnlyHint bool `json:"readOnlyHint,omitempty"`
	// DestructiveHint is set only on a tool that isn't read-only: MCP reads
	// it unset as true.
	DestructiveHint *bool `json:"destructiveHint,omitempty"`
}

// toolResult is MCP's CallToolResult.
type toolResult struct {
	Content []content `json:"content"`
	IsError bool      `json:"isError,omitempty"`
}

type content struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
}

func failed(message string) toolResult {
	return toolResult{Content: []content{{Type: "text", Text: message}}, IsError: true}
}

// succeeded is the payload as JSON: lists carry ids the model passes back,
// and prose invites it to mangle them.
func succeeded(payload any) toolResult {
	b, _ := json.MarshalIndent(payload, "", "  ")
	return toolResult{Content: []content{{Type: "text", Text: string(b)}}}
}

func writeRPC(w http.ResponseWriter, id json.RawMessage, result any, rpcErr *jsonrpc.Error) {
	out := map[string]any{"jsonrpc": "2.0", "id": id}
	if id == nil {
		out["id"] = nil
	}
	if rpcErr != nil {
		out["error"] = rpcErr
	} else {
		out["result"] = result
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}
