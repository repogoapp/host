// Package plugins is the `plugins.*` methods: a device runs a project's plugin methods
// and subscribes to its queries; the plugins themselves run in internal/plugins.
package plugins

import (
	"context"
	"encoding/json"
	"path/filepath"

	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/outcome"
	pluginscore "github.com/repogoapp/host/internal/plugins"
	"github.com/repogoapp/host/internal/rpc"
	uploadscore "github.com/repogoapp/host/internal/uploads"
)

type Deps struct {
	Plugins *pluginscore.Service
	Uploads *uploadscore.Store
	// MCPURL is a plugin's own MCP address, empty on a host that serves no
	// outside apps.
	MCPURL func(plugin string) string
}

// CallParams names a method of one of a project's plugins, as `<plugin>.<method>`.
type CallParams struct {
	// Path is the project's folder on this host.
	Path string `json:"path"`
	// Project is Path under the name older apps send.
	Project string          `json:"project,omitempty"`
	Method  string          `json:"method"`
	Input   json.RawMessage `json:"input,omitempty"`
	// Confirmed is the user's yes to the method's confirm question; without
	// it, a method that has one answers CONFIRM instead of running.
	Confirmed bool `json:"confirmed,omitempty"`
	// Ask is "writes" from the phone's voice agent: every method that isn't a
	// read answers CONFIRM until Confirmed, so the user taps, not the model.
	Ask string `json:"ask,omitempty"`
	// Uploads are files the device staged with uploads.write, which the method
	// gets as input.files; the host resolves them, so a phone never names a path.
	Uploads []string `json:"uploads,omitempty"`
}

// SubscribeParams names a query to keep running, as `<plugin>.<method>`, under
// the caller's own id; subscribing again under an id replaces it.
type SubscribeParams struct {
	Path string `json:"path"`
	// Project is Path under the name older apps send.
	Project      string          `json:"project,omitempty"`
	Method       string          `json:"method"`
	Input        json.RawMessage `json:"input,omitempty"`
	Subscription string          `json:"subscription"`
}

type UnsubscribeParams struct {
	Subscription string `json:"subscription"`
}

// ListParams names the project the plugins run for; empty is the environment alone.
type ListParams struct {
	Path    string `json:"path" doc:"The project's folder, which decides the pages that match; empty is the environment alone"`
	Project string `json:"project,omitempty" doc:"path, under the name older apps send"`
}

// GetParams names one environment plugin.
type GetParams struct {
	Path    string `json:"path" doc:"As in plugins.list"`
	Project string `json:"project,omitempty" doc:"path, under the name older apps send"`
	Plugin  string `json:"plugin"`
}

// LogsParams narrows the console lines plugins wrote; every field may be left out.
type LogsParams struct {
	Plugin string `json:"plugin" doc:"Only this plugin's lines; empty is every plugin"`
	Level  string `json:"level" doc:"This level and worse: debug, info, warn or error; empty is every level"`
	Method string `json:"method" doc:"Only lines written while this method ran, as <plugin>.<method>"`
	Since  int64  `json:"since" doc:"Only lines at or after this time, in ms since the epoch"`
	Until  int64  `json:"until" doc:"Only lines before this time, in ms since the epoch"`
	Query  string `json:"query" doc:"Only lines whose text contains this"`
	Limit  int    `json:"limit" doc:"At most this many, newest first; 100 unless said, at most 1000"`
}

type LogsResult struct {
	Lines []pluginscore.LogLine `json:"lines"`
}

// KeysParams narrows the keys to one environment plugin; empty is every one.
type KeysParams struct {
	Plugin string `json:"plugin" doc:"Only this plugin's key; empty is every plugin's"`
}

// KeysResult is every environment plugin with a method that takes a key over HTTP.
type KeysResult struct {
	Plugins []pluginscore.KeyedPlugin `json:"plugins"`
}

// URLsParams narrows the list to one environment plugin; empty is every one.
type URLsParams struct {
	Plugin string `json:"plugin" doc:"Only this plugin's methods; empty is every plugin's"`
}

// URLsResult is every environment plugin method that answers HTTP.
type URLsResult struct {
	Methods []pluginscore.ServedMethod `json:"methods"`
}

// CreateParams names a new environment plugin and how it shows.
type CreateParams struct {
	Name  string `json:"name" doc:"Its folder and id: lowercase letters, digits and hyphens, starting with a letter"`
	Title string `json:"title,omitempty" doc:"The name devices show; the name in words when left out"`
	// NoPage is false by default so the usual plugin gets its page and tab entry.
	NoPage bool `json:"no_page,omitempty" doc:"No page and no Plugins tab entry, for a plugin only agents call"`
}

// CreateResult is what plugins.create wrote.
type CreateResult struct {
	Dir   string   `json:"dir" doc:"The plugin's folder"`
	Files []string `json:"files" doc:"Every file written"`
	Page  string   `json:"page,omitempty" doc:"Its page, as a page: action opens it; linked from plugin.ui"`
	// TabMade says plugin.ui, the Plugins tab, was new.
	TabMade bool `json:"tab_made,omitempty"`
	// SDKInstalled says @repogo/plugins is installed beside the plugins, which its test needs.
	SDKInstalled bool   `json:"sdk_installed"`
	Next         string `json:"next" doc:"What to do now"`
}

// KeyParams names an environment plugin.
type KeyParams struct {
	Plugin string `json:"plugin"`
}

func Register(r *rpc.Router, d Deps) {
	// For devices, the desktop app and `repogo plugins` on this machine; not a tool, so agents
	// and plugins can't call it (they have the plugins tool and ctx.plugins).
	rpc.Add(r, "plugins.list", d.list)
	rpc.Add(r, "plugins.get", d.get)
	rpc.Add(r, "plugins.logs", d.logs, rpc.MCP, rpc.NotRemote, rpc.Tool("The console lines plugins wrote, newest first, each with the plugin, "+
		"the method and the call that wrote it, and errors methods threw. Read it when a plugin or a card showing one misbehaves. "+
		"An agent reads the text of lines its own chat's calls wrote; a line from another caller (a card, a cron, another chat) "+
		"keeps its plugin, method, level and time but not its text. Secrets are masked."),
		rpc.Read, rpc.LiveOn("plugins.logged"))
	// Not offered to agents or plugins: a key opens a plugin to the internet.
	rpc.Add(r, "plugins.keys", d.keys)
	rpc.Add(r, "plugins.urls", d.urls, rpc.MCP, rpc.Tool("The environment's plugin methods that answer plain HTTP: each URL, "+
		"device (this machine and its containers) or public (the internet), and whether it needs the plugin's key, "+
		"which the user prints with repogo keys <plugin>."), rpc.Read)
	rpc.Add(r, "plugins.create", d.create, rpc.MCP, rpc.Tool("Start a new environment plugin from RepoGo's starter: "+
		"~/.repogo/plugins/<name>/app.ts with one read, <name>.test.ts, and unless no_page, pages/index.ui showing that read, "+
		"linked from plugin.ui (the Plugins tab). Use it instead of writing those by hand, then edit app.ts. "+
		"It refuses a name that's taken and writes nothing then. Not in plan mode."), rpc.Write)
	rpc.Add(r, "plugins.call", d.call)
	rpc.Add(r, "plugins.subscribe", d.subscribe)
	rpc.Add(r, "plugins.unsubscribe", d.unsubscribe)
	rpc.Add(r, "plugins.create_key", d.createKey)
	rpc.Add(r, "plugins.delete_key", d.deleteKey)
}

// logs answers a device every line; an agent gets the text of its own chat's
// calls only, so a chat in one project never reads what another's plugins printed.
func (d Deps) logs(ctx context.Context, c rpc.Caller, p LogsParams) (LogsResult, error) {
	q := pluginscore.LogQuery{
		Plugin: p.Plugin, Level: p.Level, Method: p.Method, Since: p.Since, Until: p.Until, Query: p.Query, Limit: p.Limit,
	}
	if c.Agent != nil {
		q.Chat = c.Agent.ChatID
	}
	lines, err := d.Plugins.Logs(ctx, q)
	return LogsResult{Lines: lines}, err
}

// list is every environment plugin, and the crons. A device gets no methods,
// as it shows them only in plugins.get; repogo plugins counts them.
func (d Deps) list(ctx context.Context, c rpc.Caller, p ListParams) (pluginscore.Listing, error) {
	path, err := rpc.ProjectPath(p.Path, p.Project)
	if err != nil {
		return pluginscore.Listing{}, err
	}
	listing, err := d.Plugins.Listing(ctx, path)
	if c.Scope == rpc.ScopeRemote {
		for i := range listing.Plugins {
			listing.Plugins[i].Methods = nil
		}
	}
	return listing, err
}

// get is one plugin in full: schemas, URLs, key status, pages and crons.
func (d Deps) get(ctx context.Context, _ rpc.Caller, p GetParams) (pluginscore.Detail, error) {
	if p.Plugin == "" {
		return pluginscore.Detail{}, rpc.ErrInvalidParams
	}
	path, err := rpc.ProjectPath(p.Path, p.Project)
	if err != nil {
		return pluginscore.Detail{}, err
	}
	detail, err := d.Plugins.Detail(ctx, path, p.Plugin)
	for i, m := range detail.Methods {
		// "object" is an input with no fields, so there is nothing to show.
		if takes := pluginscore.Shape(m.InputSchema); takes != "object" {
			detail.Methods[i].Takes = takes
		}
		detail.Methods[i].Returns = pluginscore.Shape(m.OutputSchema)
	}
	if detail.MCP {
		detail.MCPURL = d.MCPURL(detail.Name)
	}
	return detail, err
}

func (d Deps) keys(ctx context.Context, _ rpc.Caller, p KeysParams) (KeysResult, error) {
	keyed, err := d.Plugins.Keys(ctx, p.Plugin)
	return KeysResult{Plugins: keyed}, err
}

func (d Deps) urls(ctx context.Context, _ rpc.Caller, p URLsParams) (URLsResult, error) {
	served, err := d.Plugins.Served(ctx, p.Plugin)
	return URLsResult{Methods: served}, err
}

// askWrites is the Ask that asks before everything that isn't a read.
const askWrites = "writes"

func (d Deps) call(ctx context.Context, c rpc.Caller, p CallParams) (outcome.Answer, error) {
	if p.Method == "" {
		return outcome.Answer{}, rpc.ErrInvalidParams
	}
	path, err := rpc.ProjectPath(p.Path, p.Project)
	if err != nil {
		return outcome.Answer{}, err
	}
	var files []uploadscore.File
	if len(p.Uploads) > 0 {
		held, release, err := d.Uploads.Hold(c.Device, path, p.Uploads)
		if err != nil {
			return outcome.Answer{}, err
		}
		defer release()
		files = held
	}
	if p.Ask == askWrites {
		return d.Plugins.CallAskingWrites(ctx, path, p.Method, p.Input, files, p.Confirmed, pluginscore.Origin{Caller: pluginscore.CallerCard, Device: string(c.Device)})
	}
	return d.Plugins.Call(ctx, path, p.Method, p.Input, files, p.Confirmed, pluginscore.Origin{Caller: pluginscore.CallerCard, Device: string(c.Device)})
}

// subscribe runs a query now and again whenever a write changes its answer,
// pushing plugins.data to the calling device until it unsubscribes or leaves.
func (d Deps) subscribe(ctx context.Context, c rpc.Caller, p SubscribeParams) (pluginscore.Subscribed, error) {
	if p.Method == "" {
		return pluginscore.Subscribed{}, rpc.ErrInvalidParams
	}
	path, err := rpc.ProjectPath(p.Path, p.Project)
	if err != nil {
		return pluginscore.Subscribed{}, err
	}
	return d.Plugins.Subscribe(ctx, c.Device, path, p.Method, p.Subscription, p.Input)
}

func (d Deps) unsubscribe(ctx context.Context, c rpc.Caller, p UnsubscribeParams) (rpc.Ack, error) {
	return rpc.OK, d.Plugins.Unsubscribe(ctx, c.Device, p.Subscription)
}

func (d Deps) createKey(ctx context.Context, c rpc.Caller, p KeyParams) (pluginscore.KeyedPlugin, error) {
	if p.Plugin == "" {
		return pluginscore.KeyedPlugin{}, rpc.ErrInvalidParams
	}
	return d.Plugins.CreateKey(ctx, p.Plugin, c.Device)
}

func (d Deps) deleteKey(_ context.Context, c rpc.Caller, p KeyParams) (rpc.Ack, error) {
	if p.Plugin == "" {
		return rpc.Ack{}, rpc.ErrInvalidParams
	}
	return rpc.OK, d.Plugins.DeleteKey(p.Plugin, c.Device)
}

// create writes a plugin from the starter, as `repogo plugins new` does.
func (d Deps) create(_ context.Context, c rpc.Caller, p CreateParams) (CreateResult, error) {
	if c.Agent != nil && c.Agent.Mode == "plan" {
		return CreateResult{}, errkind.New(errkind.Denied, "this chat is in plan mode, so plugins.create doesn't run; put it in the plan")
	}
	made, err := d.Plugins.Create(p.Name, p.Title, !p.NoPage)
	if err != nil {
		return CreateResult{}, errkind.ErrInvalid.Errorf("%s", err)
	}
	out := CreateResult{Dir: made.Dir, Files: made.Files, Page: made.Page, TabMade: made.TabMade, SDKInstalled: made.SDKInstalled}
	out.Next = "Build it out in " + made.Dir + "/app.ts (keep API clients and logic in files beside it), then run bun test there."
	if made.Page != "" {
		out.Next += " Its page is linked from the Plugins tab; change it to show what the plugin does."
	}
	if !made.SDKInstalled {
		out.Next += " The test needs @repogo/plugins/testing: run bun add -d @repogo/plugins@latest in " + filepath.Dir(made.Dir) + " once."
	}
	return out, nil
}
