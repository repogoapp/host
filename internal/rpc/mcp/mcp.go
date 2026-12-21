// Package mcp is the `mcp.*` methods: the MCP servers this host hands its
// agents, connected from a device and switched on per project, and their
// tools called for a device's cards.
package mcp

import (
	"context"
	"encoding/json"

	"github.com/repogoapp/host/internal/agent"
	mcpcore "github.com/repogoapp/host/internal/mcp"
	"github.com/repogoapp/host/internal/outcome"
	"github.com/repogoapp/host/internal/repogomcp"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/store"
)

type Deps struct {
	MCP *mcpcore.Service
	// Tokens are what apps outside RepoGo call its MCP server with.
	Tokens *repogomcp.Tokens
	// Server is that MCP server, which knows what each app may call there.
	Server *repogomcp.Server
}

type ServerParams struct {
	ID string `json:"id"`
}

// ListParams' project is optional: with one, root is the project a server's
// switch lands on for it.
type ListParams struct {
	Project string `json:"project"`
}

type ListResult struct {
	Servers  []mcpcore.Server  `json:"servers" wire:"array"`
	Builtins []mcpcore.Builtin `json:"builtins" wire:"array"`
	Root     string            `json:"root,omitempty"`
}

type RenameParams struct {
	ServerParams
	Label string `json:"label"`
}

type SetEnabledParams struct {
	ServerParams
	Project string `json:"project"`
	Enabled bool   `json:"enabled"`
}

// CallParams names a tool of a server switched on for the project, by the
// key an agent knows the server by.
type CallParams struct {
	Project string          `json:"project"`
	Server  string          `json:"server"`
	Tool    string          `json:"tool"`
	Input   json.RawMessage `json:"input,omitempty"`
	// Read is a card's Data loading: only a read-only tool runs.
	Read bool `json:"read,omitempty"`
	// Confirmed is the user's yes; without it a destructive tool answers
	// CONFIRM instead of running.
	Confirmed bool `json:"confirmed,omitempty"`
	// Ask is "writes" from the phone's voice agent: every tool that isn't
	// read-only answers CONFIRM until Confirmed, so the user taps, not the model.
	Ask string `json:"ask,omitempty"`
}

// Token is an app outside RepoGo signed in to the MCP server, as Connected
// Apps lists it; never with its tokens, which only the app holds.
type Token struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	PermissionMode string `json:"permission_mode"`
	// Plugin is the one plugin the app reaches; empty is everything.
	Plugin    string `json:"plugin,omitempty"`
	CreatedAt int64  `json:"created_at"`
	// Zero until the app calls.
	LastUsedAt int64 `json:"last_used_at,omitempty"`
}

func token(t store.MCPToken) Token {
	return Token{
		ID: t.ID, Name: t.Name, PermissionMode: t.PermissionMode, Plugin: repogomcp.ScopedPlugin(t.Scope),
		CreatedAt: t.CreatedAt, LastUsedAt: t.LastUsedAt,
	}
}

// TokensResult is every signed-in app, newest first, and the address an app
// adds as an MCP server.
type TokensResult struct {
	Tokens []Token `json:"tokens" wire:"array"`
	URL    string  `json:"url"`
}

type DeleteTokenParams struct {
	ID string `json:"id"`
}

// SignIn is an app such as Claude asking, from its OAuth sign-in, to be let in.
type SignIn struct {
	ID string `json:"id"`
	// Client is the name the app gave; RedirectHost is where its answer
	// goes, which says who is asking: claude.ai.
	Client       string `json:"client"`
	RedirectHost string `json:"redirect_host"`
	// Plugin is the one plugin it asks for; empty is everything.
	Plugin    string `json:"plugin,omitempty"`
	CreatedAt int64  `json:"created_at"`
}

type SignInsResult struct {
	SignIns []SignIn `json:"sign_ins" wire:"array"`
}

// ApproveSignInParams' permission_mode is the most a chat the app starts or
// messages may get; approval-required when empty. All lets the app call
// everything, else only Tools, as mcp.set_token_tools takes them.
type ApproveSignInParams struct {
	ID             string   `json:"id"`
	PermissionMode string   `json:"permission_mode,omitempty"`
	All            bool     `json:"all"`
	Tools          []string `json:"tools,omitempty"`
}

// ApproveSignInResult's code is what the user types into the sign-in page;
// only then is the app let in.
type ApproveSignInResult struct {
	Code string `json:"code"`
}

type DenySignInParams struct {
	ID string `json:"id"`
}

type TokenToolsParams struct {
	ID string `json:"id"`
}

// SignInStatusParams names a sign-in.
type SignInStatusParams struct {
	ID string `json:"id"`
}

// SignInStatusResult is where a sign-in stands: waiting (on Allow), allowed
// (waiting on its code), completed (the app is in), or ended.
type SignInStatusResult struct {
	Status string `json:"status"`
}

// SignInToolsParams names a sign-in waiting on Allow.
type SignInToolsParams struct {
	ID string `json:"id"`
}

// TokenToolsResult is what an app may call: All when everything is on,
// tools added later included, and a switch for each thing its server offers.
type TokenToolsResult struct {
	All   bool        `json:"all"`
	Tools []TokenTool `json:"tools" wire:"array"`
}

// TokenTool is one switch. Name is what's saved: a host method
// ("chats.start"), "plugin:<name>", "hosts" for the other environments, or a
// plugin's method on a plugin's own server.
type TokenTool struct {
	Name string `json:"name"`
	// Group is what the page puts it under: the method's family ("chats"),
	// "plugin" for the plugins themselves, "hosts", or the plugin's name.
	Group       string `json:"group"`
	Description string `json:"description,omitempty"`
	ReadOnly    bool   `json:"read_only"`
	On          bool   `json:"on"`
}

// SetTokenToolsParams turns everything on, or only Tools; names the app's
// server doesn't offer are dropped.
type SetTokenToolsParams struct {
	ID    string   `json:"id"`
	All   bool     `json:"all"`
	Tools []string `json:"tools,omitempty"`
}

// SetTokenModeParams is the most a chat app ID starts or messages may get.
type SetTokenModeParams struct {
	ID             string `json:"id"`
	PermissionMode string `json:"permission_mode"`
}

// AskWrites is the Ask that asks before everything that isn't a read.
const AskWrites = "writes"

func Register(r *rpc.Router, d Deps) {
	rpc.Add(r, "mcp.list", d.list)
	rpc.Add(r, "mcp.rename", d.rename)
	rpc.Add(r, "mcp.set_enabled", d.setEnabled)
	rpc.Add(r, "mcp.remove", d.remove)
	// Plugins: ctx.mcp reaches the project's servers through it.
	rpc.Add(r, "mcp.call", d.call, rpc.Plugins)
	// Only a paired phone sees tokens and answers sign-ins: never an agent, a
	// plugin or a token. Tokens are made only by a sign-in (repogomcp/oauth.go).
	rpc.Add(r, "mcp.tokens", d.tokens, rpc.Paired)
	rpc.Add(r, "mcp.delete_token", d.deleteToken, rpc.Paired)
	rpc.Add(r, "mcp.sign_ins", d.signIns, rpc.Paired)
	rpc.Add(r, "mcp.approve_sign_in", d.approveSignIn, rpc.Paired)
	rpc.Add(r, "mcp.deny_sign_in", d.denySignIn, rpc.Paired)
	rpc.Add(r, "mcp.sign_in_tools", d.signInTools, rpc.Paired)
	rpc.Add(r, "mcp.sign_in_status", d.signInStatus, rpc.Paired)
	rpc.Add(r, "mcp.token_tools", d.tokenTools, rpc.Paired)
	rpc.Add(r, "mcp.set_token_tools", d.setTokenTools, rpc.Paired)
	rpc.Add(r, "mcp.set_token_mode", d.setTokenMode, rpc.Paired)
}

func (d Deps) list(_ context.Context, _ rpc.Caller, a ListParams) (ListResult, error) {
	l := d.MCP.List(a.Project)
	return ListResult{Servers: l.Servers, Builtins: l.Builtins, Root: l.Root}, nil
}

func (d Deps) rename(_ context.Context, _ rpc.Caller, a RenameParams) (rpc.Ack, error) {
	return rpc.OK, d.MCP.Rename(a.ID, a.Label)
}

func (d Deps) setEnabled(_ context.Context, _ rpc.Caller, a SetEnabledParams) (rpc.Ack, error) {
	return rpc.OK, d.MCP.SetEnabled(a.ID, a.Project, a.Enabled)
}

func (d Deps) remove(_ context.Context, _ rpc.Caller, a ServerParams) (rpc.Ack, error) {
	return rpc.OK, d.MCP.Remove(a.ID)
}

func (d Deps) call(ctx context.Context, c rpc.Caller, a CallParams) (outcome.Answer, error) {
	if a.Project == "" || a.Server == "" || a.Tool == "" {
		return outcome.Answer{}, rpc.ErrInvalidParams
	}
	a = heldTo(c, a)
	return d.MCP.Call(ctx, a.Project, a.Server, a.Tool, a.Input, a.Read, a.Confirmed, a.Ask == AskWrites)
}

// heldTo is a call as its caller may make it: a plugin's read and its yes are
// what the plugins runtime says of the calling method, never the params', so
// ctx.host("mcp.call", …) can't widen what ctx.mcp may do.
func heldTo(c rpc.Caller, a CallParams) CallParams {
	if c.Plugin != "" {
		a.Read = a.Read || c.PluginRead
		a.Confirmed = c.PluginConfirmed
	}
	return a
}

func (d Deps) tokens(context.Context, rpc.Caller, rpc.None) (TokensResult, error) {
	list, err := d.Tokens.List()
	if err != nil {
		return TokensResult{}, err
	}
	out := TokensResult{Tokens: make([]Token, 0, len(list)), URL: d.Tokens.URL()}
	for _, t := range list {
		out.Tokens = append(out.Tokens, token(t))
	}
	return out, nil
}

func (d Deps) deleteToken(_ context.Context, c rpc.Caller, a DeleteTokenParams) (rpc.Ack, error) {
	return rpc.OK, d.Tokens.Revoke(a.ID, c.Device)
}

func (d Deps) signIns(context.Context, rpc.Caller, rpc.None) (SignInsResult, error) {
	list, err := d.Tokens.SignIns()
	if err != nil {
		return SignInsResult{}, err
	}
	out := SignInsResult{SignIns: make([]SignIn, 0, len(list))}
	for _, s := range list {
		out.SignIns = append(out.SignIns, SignIn{
			ID: s.ID, Client: s.Client, RedirectHost: s.RedirectHost, Plugin: s.Plugin, CreatedAt: s.CreatedAt.UnixMilli(),
		})
	}
	return out, nil
}

func (d Deps) approveSignIn(ctx context.Context, c rpc.Caller, a ApproveSignInParams) (ApproveSignInResult, error) {
	code, err := d.Server.ApproveSignIn(ctx, a.ID, agent.PermissionMode(a.PermissionMode), a.All, a.Tools, c.Device)
	return ApproveSignInResult{Code: code}, err
}

func (d Deps) denySignIn(_ context.Context, c rpc.Caller, a DenySignInParams) (rpc.Ack, error) {
	return rpc.OK, d.Tokens.DenySignIn(a.ID, c.Device)
}

func (d Deps) signInStatus(_ context.Context, _ rpc.Caller, a SignInStatusParams) (SignInStatusResult, error) {
	status, err := d.Tokens.SignInStatus(a.ID)
	return SignInStatusResult{Status: status}, err
}

// signInTools is what the sign-in's app could be let call, all off, for its
// Allow sheet to pick from: the user opts in to each.
func (d Deps) signInTools(ctx context.Context, _ rpc.Caller, a SignInToolsParams) (TokenToolsResult, error) {
	switches, err := d.Server.SignInTools(ctx, a.ID)
	return tokenTools(false, switches, err)
}

func (d Deps) tokenTools(ctx context.Context, _ rpc.Caller, a TokenToolsParams) (TokenToolsResult, error) {
	return tokenTools(d.Server.AppTools(ctx, a.ID))
}

func (d Deps) setTokenTools(ctx context.Context, _ rpc.Caller, a SetTokenToolsParams) (TokenToolsResult, error) {
	return tokenTools(d.Server.SetAppTools(ctx, a.ID, a.All, a.Tools))
}

func (d Deps) setTokenMode(_ context.Context, _ rpc.Caller, a SetTokenModeParams) (Token, error) {
	tok, err := d.Tokens.SetMode(a.ID, agent.PermissionMode(a.PermissionMode))
	if err != nil {
		return Token{}, err
	}
	return token(tok), nil
}

func tokenTools(all bool, switches []repogomcp.ToolSwitch, err error) (TokenToolsResult, error) {
	if err != nil {
		return TokenToolsResult{}, err
	}
	out := TokenToolsResult{All: all, Tools: make([]TokenTool, 0, len(switches))}
	for _, t := range switches {
		out.Tools = append(out.Tools, TokenTool{Name: t.Name, Group: t.Group, Description: t.Description, ReadOnly: t.ReadOnly, On: t.On})
	}
	return out, nil
}
