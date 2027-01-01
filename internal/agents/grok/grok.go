// Package grok owns xAI's Grok Build CLI (grok): its install definition,
// sign-in and models, and its chats, which run over the Agent Client
// Protocol (`grok agent stdio`, the CLI's own server) on the host's ACP
// runner.
package grok

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agentcatalog"
	"github.com/repogoapp/host/internal/agents/acp"
	"github.com/repogoapp/host/internal/chatwire"
	"github.com/repogoapp/host/internal/clitool"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/toollabel"
)

// categoryEffort is the session option category of grok's reasoning effort.
const categoryEffort = "thought_level"

// name is what every screen calls it.
const name = "Grok"

// definition is Grok's descriptor and install configuration for the grok
// folder home.
func definition(home string) agent.Provider {
	return agent.Provider{
		Company: "xai",
		Tool: clitool.Tool{
			Kind:     string(agent.KindGrok),
			Name:     name,
			Category: clitool.CategoryAgent,
			Spec: clitool.Spec{
				Command: "grok",
				// Where Package links it (on Windows through the junction
				// clitool makes beside the versions); it updates by fetching again.
				NativePaths: []string{".local/bin/grok", ".local/share/grok-current/package/bin/grok"},
				// xAI's installer and its npm package, which keep grok updated
				// themselves.
				LinkFrom: []string{".grok/bin/grok"},
				Package:  release,
				Latest:   latestVersion,
				// An API key signs grok in by itself.
				AuthEnv:   []string{"XAI_API_KEY", "GROK_CODE_XAI_API_KEY"},
				AuthProbe: func(context.Context, string) (bool, string, *clitool.Account) { return signedIn(home) },
				// xAI's device code, which grok polls for itself.
				LoginArgs:  []string{"login", "--device-code"},
				LoginEnv:   []string{"NO_COLOR=1"},
				LoginRead:  loginLine,
				LogoutArgs: []string{"logout"},
			},
		},
	}
}

// signedIn reads grok's credentials file: signed in when an account in it
// holds a token or a refresh token, or an API key is in the environment.
func signedIn(home string) (bool, string, *clitool.Account) {
	for _, env := range []string{"XAI_API_KEY", "GROK_CODE_XAI_API_KEY"} {
		if os.Getenv(env) != "" {
			return true, "env:" + env, nil
		}
	}
	path := filepath.Join(home, "auth.json")
	var scopes map[string]struct {
		Key          string `json:"key"`
		RefreshToken string `json:"refresh_token"`
		Email        string `json:"email"`
	}
	if !clitool.ReadJSON(path, &scopes) {
		return false, "", nil
	}
	for _, s := range scopes {
		if s.Key != "" || s.RefreshToken != "" {
			var account *clitool.Account
			if s.Email != "" {
				account = &clitool.Account{Email: s.Email}
			}
			return true, path, account
		}
	}
	return false, "", nil
}

// Provider is this host's Grok: the ACP runner configured for grok.
type Provider struct {
	deps agent.Dependencies
	run  *acp.Provider
	// home is grok's own folder, where it keeps its sessions, hooks and
	// sign-in.
	home  string
	trust *trust
}

// New builds this host's Grok provider. A Root in deps (tests, the hermetic
// test host) keeps its chats under it.
func New(deps agent.Dependencies) *Provider {
	home := os.Getenv("GROK_HOME")
	if home == "" {
		user, _ := os.UserHomeDir()
		home = filepath.Join(user, ".grok")
	}
	if deps.Root != "" {
		home = filepath.Join(deps.Root, string(agent.KindGrok), "home")
	}
	p := &Provider{deps: deps, home: home, trust: &trust{}}
	if deps.State != "" {
		p.trust.path = filepath.Join(deps.State, trustFile)
	}
	p.run = acp.NewWith(deps, acp.Config{
		Kind: agent.KindGrok, Name: name, Home: string(agent.KindGrok),
		Find:        p.launch,
		Settings:    settings,
		Mode:        mode,
		Allows:      allows,
		OwnTools:    true,
		SessionMeta: rules,
		Steers:      true,
		Adopt:       p.adoptable,
		Tool:        tool,
		ToolName:    toolName,
		Output: func(_, _ string, _ json.RawMessage, sent string) (string, bool) {
			return mcpText(sent), true
		},
		Usage: promptUsage,
		Shows: shows,
		Trust: p.trust.check,
		// Its sign-in saved by `grok login`.
		CallAuth: "cached_token",
	})
	return p
}

func (p *Provider) Kind() agent.Kind { return agent.KindGrok }
func (p *Provider) Name() string     { return name }

// Definition is the install configuration with this host's grok folder,
// which the shared inventory installs, updates and signs in with.
func (p *Provider) Definition() agent.Provider {
	d := definition(p.home)
	d.Tool.Home = p.home
	return d
}

// Available is false until grok is installed; a signed-out grok says so in
// its turn.
func (p *Provider) Available() error {
	if err := p.run.Available(); err != nil {
		return err
	}
	if _, err := exec.LookPath(executable()); err != nil {
		return errors.New("Grok CLI not installed")
	}
	return nil
}

func (p *Provider) Send(ctx context.Context, req agent.TurnRequest, io agent.TurnIO) (agent.Result, error) {
	return p.run.Send(ctx, req, io)
}

// Steer sends req after the chat's running prompt; grok queues it and
// answers it next, in the same turn.
func (p *Provider) Steer(ctx context.Context, turnID, id string, req agent.TurnRequest) error {
	return p.run.Steer(ctx, turnID, id, req)
}

// Sessions is Grok's chats: RepoGo's, and the ones grok ran on its own.
func (p *Provider) Sessions() session.Provider { return &history{host: p.run.Chats(), p: p} }

func (p *Provider) ToolRow(call agent.ToolCall) chatwire.Tool  { return p.run.ToolRow(call) }
func (p *Provider) Resolve(call agent.ToolCall) agent.ToolCall { return resolve(p.run, call) }
func (p *Provider) Close()                                     { p.run.Close() }

// launch runs `grok agent stdio` in the chat's folder, one process per
// folder: a session's tools work where the process runs. A folder trusted
// here runs with --trust, so grok loads its own config there too.
func (p *Provider) launch(cwd string) (acp.Launch, error) {
	bin := executable()
	m := acp.Launch{
		ID: string(agent.KindGrok), Name: name,
		Command: bin, Args: []string{"agent", "stdio"},
		Dir: bin, Project: cwd, Fingerprint: bin,
	}
	if cwd != "" && p.trust.trusted(cwd) {
		m.Args = append([]string{"--trust"}, m.Args...)
		m.Fingerprint += " trusted"
	}
	return m, nil
}

// adoptable is the folder of a session grok ran on its own, for a turn that
// continues it from RepoGo.
func (p *Provider) adoptable(id string) (string, bool) {
	s, ok := p.sessionsByID()[id]
	if !ok || s.cwd == "" {
		return "", false
	}
	return s.cwd, true
}

// executable is the native install when there is one, else grok on PATH.
func executable() string { return clitool.PreferredExecutable(definition("").Tool.Spec) }

// Catalog is the models grok's sessions offer and the reasoning efforts of
// each, read from a session opened for it in a folder of its own.
func (p *Provider) Catalog(ctx context.Context) (agentcatalog.Catalog, error) {
	if _, err := exec.LookPath(executable()); err != nil {
		return agentcatalog.Catalog{}, errors.New("grok not installed")
	}
	dir, err := p.catalogDir()
	if err != nil {
		return agentcatalog.Catalog{}, err
	}
	choices, err := p.run.Models(ctx, dir, categoryEffort)
	if err != nil {
		return agentcatalog.Catalog{}, err
	}
	out := agentcatalog.Catalog{Available: true, Models: make([]agentcatalog.Model, 0, len(choices))}
	for _, c := range choices {
		m := agentcatalog.Model{
			ID: c.ID, Name: c.Name, Default: c.Default,
			Efforts: c.Efforts, DefaultEffort: c.DefaultEffort,
		}
		if m.Efforts == nil {
			m.Efforts = []string{}
		}
		if c.Default {
			out.DefaultModel = c.ID
		}
		out.Models = append(out.Models, m)
	}
	return out, nil
}

// catalogDir is the folder the catalog's session opens in; its sessions are
// left out of the chat list.
func (p *Provider) catalogDir() (string, error) {
	dir := filepath.Join(os.TempDir(), "repogo-grok")
	return dir, os.MkdirAll(dir, 0o700)
}

// settings is RepoGo's reasoning level as grok's effort option, falling back
// to the next level down where a model has no Extra High (xhigh).
func settings(cfg agent.TurnConfig) map[string][]string {
	switch cfg.ReasoningLevel {
	case "low", "medium", "high":
		return map[string][]string{categoryEffort: {cfg.ReasoningLevel}}
	case "xhigh", "max":
		return map[string][]string{categoryEffort: {"xhigh", "high"}}
	}
	return nil
}

// mode is plan mode as grok's session mode, else its default: grok's
// permission modes are the host's to answer (allows).
func mode(cfg agent.TurnConfig) string {
	if cfg.Mode == "plan" {
		return "plan"
	}
	return "default"
}

// editTools are grok's tools that change a file, across its toolsets.
var editTools = map[string]bool{
	"search_replace": true, "write": true, "edit": true, "hashline_edit": true, "apply_patch": true,
}

// allows is what a turn runs without asking: RepoGo's own tools, which grok
// names repogo__<tool>, edits in auto-accept-edits, and every tool in full
// access.
func allows(cfg agent.TurnConfig, tool string) bool {
	switch {
	case cfg.PermissionMode == agent.PermissionFullAccess:
		return true
	case cfg.PermissionMode == agent.PermissionAutoAcceptEdits && editTools[tool]:
		return true
	}
	return strings.HasPrefix(tool, agent.ToolsServer+"__")
}

// shows is every call but a to-do list, which the apps draw no row for.
func shows(call agent.ToolCall) bool {
	args, _ := toollabel.Input(call.Input)
	return toolOf(call.Name, toollabel.String(args, "variant")) != "TodoWrite"
}

// rules is RepoGo's instructions as grok takes them on session/new: rules
// added to its system prompt.
func rules(text string) any { return map[string]any{"rules": text} }

// toolName is grok's name for a call's tool, from the x.ai/tool entry of the
// update's _meta; a call through use_tool is named by the tool it runs
// (server__tool), as grok's hooks name it.
func toolName(meta, input json.RawMessage) string {
	var m struct {
		Tool struct {
			Name string `json:"name"`
		} `json:"x.ai/tool"`
	}
	if json.Unmarshal(meta, &m) != nil {
		return ""
	}
	if m.Tool.Name == "use_tool" {
		var in struct {
			ToolName string `json:"tool_name"`
		}
		if json.Unmarshal(input, &in) == nil && in.ToolName != "" {
			return in.ToolName
		}
	}
	return m.Tool.Name
}
