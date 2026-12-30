package repogomcp

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/plugins"
)

// What an app outside RepoGo may call on the server it signed in to, its
// token's Tools: a host method ("chats.start"), a plugin ("plugin:lab"), the
// other environments ("hosts"), or a plugin server's method ("lab.ring").
// grantAll is everything, later tools included; a sign-in starts with it.
// What's off is hidden from tools/list and refused when called anyway.

const (
	grantAll   = "*"
	grantHosts = "hosts"
)

// pluginGrant is the entry that lets an app reach plugin.
func pluginGrant(plugin string) string { return pluginPrefix + plugin }

type grants []string

func (g grants) all() bool { return slices.Contains(g, grantAll) }

func (g grants) allows(name string) bool { return g.all() || slices.Contains(g, name) }

// allowsMethod reports whether a host method is on. hosts.list is the other
// environments' own read, so it goes with them.
func (g grants) allowsMethod(method string) bool {
	if method == "hosts.list" {
		return g.allows(grantHosts)
	}
	return g.allows(method)
}

// offersMethod reports whether an app is shown a method's tool. chats.send
// also starts chats, so either switch shows it and methodNeeded tells which.
func (g grants) offersMethod(method string) bool {
	return g.allowsMethod(method) || method == "chats.send" && g.allows("chats.start")
}

// methodNeeded is the switch a call needs: starting a chat has its own,
// whichever tool does it.
func methodNeeded(method string, args json.RawMessage) string {
	var a struct {
		Target struct {
			Cwd string `json:"cwd"`
		} `json:"target"`
	}
	if method == "chats.send" && json.Unmarshal(args, &a) == nil && a.Target.Cwd != "" {
		return "chats.start"
	}
	return method
}

// anyPlugin reports whether plugins and plugin_call have a plugin to reach.
func (g grants) anyPlugin() bool {
	return g.all() || slices.ContainsFunc(g, func(name string) bool { return strings.HasPrefix(name, pluginPrefix) })
}

// ToolSwitch is one switch on a connected app's page: a host method, a
// plugin, the other environments, or a plugin's method, and whether it's on.
type ToolSwitch struct {
	Name string
	// Group is what the page puts it under: the method's family ("chats"),
	// "plugin" for the plugins themselves (the plugins family is RepoGo's
	// own plugins.* methods), "hosts", or the plugin's name on its own server.
	Group       string
	Description string
	ReadOnly    bool
	On          bool
}

// AppTools is what app id may call: All when everything is on, and a switch
// for each thing its server offers.
func (s *Server) AppTools(ctx context.Context, id string) (all bool, switches []ToolSwitch, err error) {
	tok, err := s.cfg.Tokens.get(id)
	if err != nil {
		return false, nil, err
	}
	catalog, err := s.toolCatalog(ctx, tok.Scope, agent.PermissionMode(tok.PermissionMode))
	if err != nil {
		return false, nil, err
	}
	g := grants(tok.Tools)
	for i := range catalog {
		catalog[i].On = g.allows(catalog[i].Name)
	}
	return g.all(), catalog, nil
}

// SetAppTools turns everything on for app id, or only names. A name its
// server doesn't offer (a deleted plugin, a method since removed) is dropped.
func (s *Server) SetAppTools(ctx context.Context, id string, all bool, names []string) (bool, []ToolSwitch, error) {
	tok, err := s.cfg.Tokens.get(id)
	if err != nil {
		return false, nil, err
	}
	tools, err := s.resolveTools(ctx, tok.Scope, agent.PermissionMode(tok.PermissionMode), all, names)
	if err != nil {
		return false, nil, err
	}
	if err := s.cfg.Tokens.setTools(id, tools); err != nil {
		return false, nil, err
	}
	return s.AppTools(ctx, id)
}

// SignInTools is what the app asking in sign-in id could be let call, for
// its Allow sheet to pick from: everything, all on. The mode isn't picked
// yet, so plugins.create, which only full access gets, isn't offered.
func (s *Server) SignInTools(ctx context.Context, id string) ([]ToolSwitch, error) {
	signIn, err := s.cfg.Tokens.signIn(id)
	if err != nil {
		return nil, err
	}
	// Every switch starts off: the user opts in to what the app may call.
	return s.toolCatalog(ctx, pluginScope(signIn.Plugin), agent.PermissionApprovalRequired)
}

// ApproveSignIn allows sign-in id, its chats at most mode, calling
// everything or only names, and answers the code its page needs.
func (s *Server) ApproveSignIn(
	ctx context.Context, id string, mode agent.PermissionMode, all bool, names []string, by device.ID,
) (string, error) {
	signIn, err := s.cfg.Tokens.signIn(id)
	if err != nil {
		return "", err
	}
	tools, err := s.resolveTools(ctx, pluginScope(signIn.Plugin), mode, all, names)
	if err != nil {
		return "", err
	}
	// Nothing is on until the user picks it, and an app with nothing on
	// could only sign in to fail every call.
	if len(tools) == 0 {
		return "", errkind.New(errkind.Invalid, "turn on at least one tool before allowing the app")
	}
	return s.cfg.Tokens.ApproveSignIn(id, mode, tools, by)
}

// resolveTools is what's saved for all or names on the server scope names,
// for an app at mode: a name it doesn't offer (a deleted plugin, a method
// since removed) is dropped.
func (s *Server) resolveTools(ctx context.Context, scope string, mode agent.PermissionMode, all bool, names []string) ([]string, error) {
	if all {
		return []string{grantAll}, nil
	}
	catalog, err := s.toolCatalog(ctx, scope, mode)
	if err != nil {
		return nil, err
	}
	tools := []string{}
	for _, t := range catalog {
		if slices.Contains(names, t.Name) {
			tools = append(tools, t.Name)
		}
	}
	return tools, nil
}

// toolCatalog is everything a server offers an app at mode, read fresh: a
// plugin added since shows up, switched off unless the app has everything.
func (s *Server) toolCatalog(ctx context.Context, scope string, mode agent.PermissionMode) ([]ToolSwitch, error) {
	if plugin := ScopedPlugin(scope); plugin != "" {
		detail, err := s.cfg.Plugins.Detail(ctx, "", plugin)
		if err != nil {
			return nil, err
		}
		out := make([]ToolSwitch, 0, len(detail.Methods))
		for _, m := range detail.Methods {
			out = append(out, ToolSwitch{Name: m.Name, Group: plugin, Description: m.Description, ReadOnly: m.Effect == "read"})
		}
		return out, nil
	}
	var out []ToolSwitch
	for _, d := range hostTools {
		if d.Method == "hosts.list" || d.NotFromApp || !offeredAt(mode, d.Name) {
			continue
		}
		family, _, _ := strings.Cut(d.Method, ".")
		out = append(out, ToolSwitch{Name: d.Method, Group: family, Description: d.Description, ReadOnly: d.ReadOnly})
	}
	if s.withPlugins() {
		// Where an outside app's plugin calls run (externalTurn).
		listing, err := s.cfg.Plugins.Listing(ctx, s.cfg.Home)
		if err != nil {
			return nil, err
		}
		for _, p := range listing.Plugins {
			out = append(out, ToolSwitch{
				Name: pluginGrant(p.Name), Group: "plugin", Description: cmp.Or(p.Title, p.Name),
				ReadOnly: !slices.ContainsFunc(p.Methods, func(m plugins.ListedMethod) bool { return m.Effect != "read" }),
			})
		}
	}
	return append(out, ToolSwitch{
		Name: grantHosts, Group: grantHosts, Description: "Reach Other Environments",
	}), nil
}

// pluginReads are the host methods that answer about every plugin, by the
// list in their answer whose entries name one.
var pluginReads = map[string]string{"plugins.logs": "lines", "plugins.urls": "methods"}

// keepPlugins drops from a pluginReads answer the entries about plugins the
// app may not reach; any other answer, or everything allowed, is as it was.
func (g grants) keepPlugins(method string, out json.RawMessage) json.RawMessage {
	list, ok := pluginReads[method]
	if !ok || g.all() {
		return out
	}
	var answer map[string]json.RawMessage
	var entries []json.RawMessage
	if json.Unmarshal(out, &answer) != nil || json.Unmarshal(answer[list], &entries) != nil {
		return out
	}
	kept := slices.DeleteFunc(entries, func(entry json.RawMessage) bool {
		var named struct {
			Plugin string `json:"plugin"`
		}
		_ = json.Unmarshal(entry, &named)
		return !g.allows(pluginGrant(named.Plugin))
	})
	answer[list], _ = json.Marshal(kept)
	filtered, err := json.Marshal(answer)
	if err != nil {
		return out
	}
	return filtered
}

// outsidePluginList is the plugins tool for an outside app: only the plugins
// it may reach, and the cron lines naming them.
func (s *Server) outsidePluginList(ctx context.Context, g grants) toolResult {
	listing, err := s.cfg.Plugins.Listing(ctx, s.cfg.Home)
	if err != nil {
		return failed("RepoGo plugins: " + err.Error())
	}
	listing.Plugins = slices.DeleteFunc(listing.Plugins, func(p plugins.Listed) bool { return !g.allows(pluginGrant(p.Name)) })
	listing.Crons = slices.DeleteFunc(listing.Crons, func(c plugins.Cron) bool { return !g.allows(pluginGrant(c.Plugin)) })
	out, err := json.Marshal(listing)
	if err != nil {
		return failed("RepoGo plugins: " + err.Error())
	}
	return toolResult{Content: []content{{Type: "text", Text: string(out)}}}
}

// pluginNamed is the plugin a plugins or plugin_call call names: plugins'
// own argument, or plugin_call's method before its first dot. False when
// plugins lists them all.
func pluginNamed(tool string, args json.RawMessage) (string, bool) {
	var p struct {
		Plugin string `json:"plugin"`
		Method string `json:"method"`
	}
	_ = json.Unmarshal(args, &p)
	if tool == pluginCallTool.Name {
		plugin, _, _ := strings.Cut(p.Method, ".")
		return plugin, true
	}
	return p.Plugin, p.Plugin != ""
}

// switchedOff is the answer to a call the app's switches don't allow.
func switchedOff(what string) toolResult {
	return failed("RepoGo: this app isn't allowed " + what + ". The user can switch it on for this app in RepoGo, under Connected Apps.")
}
