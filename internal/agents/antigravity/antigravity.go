// Package antigravity owns Google's Antigravity CLI (agy): its install
// definition, sign-in and models, and its chats, which run over the Agent
// Client Protocol (`agy acp`, the CLI's own server) on the host's ACP runner.
package antigravity

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agentcatalog"
	"github.com/repogoapp/host/internal/agents/acp"
	"github.com/repogoapp/host/internal/chatwire"
	"github.com/repogoapp/host/internal/clilogin"
	"github.com/repogoapp/host/internal/clitool"
	"github.com/repogoapp/host/internal/session"
)

// Session option categories `agy acp` offers besides the model.
const (
	categoryMode   = "mode"
	categoryEffort = "thought_level"
)

// definition is Antigravity's descriptor and install configuration; status
// is the host's sign-in check, nil for the spec alone.
func definition(status *signIn) agent.Provider {
	if status == nil {
		status = &signIn{}
	}
	return agent.Provider{
		Company: "google",
		Tool: clitool.Tool{
			Kind:     string(agent.KindAntigravity),
			Name:     name,
			Category: clitool.CategoryAgent,
			Spec: clitool.Spec{
				Command: "agy",
				// Where Package links it; it updates by fetching again.
				NativePaths: []string{".local/bin/agy"},
				Package:     release,
				Latest:      latestVersion,
				// Its credentials are in the system keychain, so a status
				// command answers instead of a file.
				AuthProbe: status.probe,
				// A Google sign-in whose page shows a code to paste back.
				LoginArgs:   []string{"acp", "--login"},
				LoginRead:   loginLine,
				LoginStyle:  clilogin.StylePaste,
				AfterSignIn: func(context.Context, string) { status.clear() },
			},
		},
	}
}

// Provider is this host's Antigravity: the ACP runner configured for agy.
type Provider struct {
	deps   agent.Dependencies
	run    *acp.Provider
	status *signIn
	trust  *trust
	// home is agy's own folder, where it keeps its conversations; appHome
	// is the Antigravity desktop app's, which keeps its own; configDir is
	// where both read hooks.json.
	home, appHome, configDir string
	// logs is agy's logs read for the results ACP leaves out.
	logs logCalls
}

// New builds this host's Antigravity provider. A Root in deps (tests, the
// hermetic test host) keeps its chats under it.
func New(deps agent.Dependencies) *Provider {
	user, _ := os.UserHomeDir()
	gemini := filepath.Join(user, ".gemini")
	home, appHome, configDir := filepath.Join(gemini, "antigravity-cli"), filepath.Join(gemini, "antigravity"), filepath.Join(gemini, "config")
	if deps.Root != "" {
		root := filepath.Join(deps.Root, string(agent.KindAntigravity))
		home, appHome, configDir = filepath.Join(root, "agy"), filepath.Join(root, "app"), filepath.Join(root, "config")
	}
	p := &Provider{deps: deps, status: &signIn{}, home: home, appHome: appHome, configDir: configDir, trust: &trust{}}
	if deps.State != "" {
		p.trust.path = filepath.Join(deps.State, trustFile)
	}
	p.run = acp.NewWith(deps, acp.Config{
		Kind: agent.KindAntigravity, Name: name, Home: string(agent.KindAntigravity),
		Find:        p.launch,
		Settings:    settings,
		Allows:      allows,
		OwnTools:    true,
		SessionMeta: systemPrompt,
		Steers:      true,
		MCPOverHTTP: true,
		Adopt:       p.adoptable,
		Past:        p.past,
		Process:     p.process,
		Tool:        tool,
		Output:      p.output,
		Trust:       p.trust.check,
	})
	return p
}

func (p *Provider) Kind() agent.Kind { return agent.KindAntigravity }
func (p *Provider) Name() string     { return name }

// name is what every screen calls it.
const name = "Antigravity"

// Definition is the install configuration with this host's agy folder, which
// the shared inventory installs, updates and signs in with.
func (p *Provider) Definition() agent.Provider {
	d := definition(p.status)
	d.Tool.Home = p.home
	return d
}

// Available is false until agy is installed; a signed-out agy says so in
// its turn.
func (p *Provider) Available() error {
	if err := p.run.Available(); err != nil {
		return err
	}
	if _, err := exec.LookPath(executable()); err != nil {
		return errors.New("Antigravity CLI not installed")
	}
	return nil
}

func (p *Provider) Send(ctx context.Context, req agent.TurnRequest, io agent.TurnIO) (agent.Result, error) {
	if c, ok := p.conversations()[req.SessionID]; ok && c.app && c.running {
		return agent.Result{}, errRunningInApp
	}
	return p.run.Send(ctx, req, io)
}

// errRunningInApp is a turn sent to a chat the desktop app is answering:
// both would write it at once. One that is only open there is fine.
var errRunningInApp = errors.New("Antigravity is answering this chat in its app. Send again when it's done")

// Steer sends req into the chat's running turn; agy reads it before its next
// step.
func (p *Provider) Steer(ctx context.Context, turnID, id string, req agent.TurnRequest) error {
	return p.run.Steer(ctx, turnID, id, req)
}

// Fork copies a chat with agy's own fork, also one its app is answering.
func (p *Provider) Fork(ctx context.Context, req agent.ForkRequest) (string, error) {
	return p.run.Fork(ctx, req)
}

// Sessions is Antigravity's chats: RepoGo's, and the ones agy ran on its own.
func (p *Provider) Sessions() session.Provider { return &history{host: p.run.Chats(), p: p} }

// adoptable is the folder of a conversation agy or the desktop app ran on
// its own, for a turn that continues it from RepoGo.
func (p *Provider) adoptable(id string) (string, bool) {
	c := p.conversations()[id]
	if c.cwd == "" {
		return "", false
	}
	if _, err := os.Stat(c.log); err != nil {
		return "", false
	}
	return c.cwd, true
}

// past is a conversation's turns from its log.
func (p *Provider) past(id string) ([]agent.Event, error) {
	return session.ReadAll(session.Meta{ID: id, Path: p.sessionLog(id)}, p.Sessions())
}

func (p *Provider) ToolRow(call agent.ToolCall) chatwire.Tool { return p.run.ToolRow(call) }
func (p *Provider) Close()                                    { p.run.Close() }
func (p *Provider) launch(cwd string) (acp.Launch, error)     { return launch(cwd), nil }

// Resolve is a call as its page shows it: a subagent's with its report, as
// agy only answers that it started one.
func (p *Provider) Resolve(call agent.ToolCall) agent.ToolCall {
	call = p.run.Resolve(call)
	if m := startedSubagent.FindStringSubmatch(call.Output); m != nil && call.Name == "Task" {
		call.Output = p.report(m[1])
	}
	return call
}

// launch runs `agy acp` in the chat's folder, one process per folder: a
// session's tools work where the process runs.
func launch(cwd string) acp.Launch {
	bin := executable()
	return acp.Launch{
		ID: string(agent.KindAntigravity), Name: name,
		Command: bin, Args: []string{"acp"},
		Dir: bin, Project: cwd, Fingerprint: bin,
	}
}

// process runs a desktop-app chat on an agy of its own, pointed at the app's
// folder by agy's --app_data_dir (unlisted in its help; a name under
// ~/.gemini), so the turn continues the app's conversation in place.
func (p *Provider) process(m acp.Launch, session string) acp.Launch {
	if !p.conversations()[session].app {
		return m
	}
	m.Args = append([]string{"--app_data_dir=" + filepath.Base(p.appHome)}, m.Args...)
	m.Dir, m.Fingerprint = p.appHome, m.Fingerprint+" app"
	return m
}

// executable is the native install when there is one, else agy on PATH.
func executable() string { return clitool.PreferredExecutable(definition(nil).Tool.Spec) }

// Catalog is the models agy's sessions offer and the thinking levels of each,
// read from a session opened for it in a folder of its own.
func (p *Provider) Catalog(ctx context.Context) (agentcatalog.Catalog, error) {
	if _, err := exec.LookPath(executable()); err != nil {
		return agentcatalog.Catalog{}, errors.New("agy not installed")
	}
	dir := filepath.Join(os.TempDir(), "repogo-antigravity")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return agentcatalog.Catalog{}, err
	}
	choices, err := p.run.Models(ctx, dir, categoryEffort)
	if err != nil {
		return agentcatalog.Catalog{}, err
	}
	out := agentcatalog.Catalog{Available: true, Models: make([]agentcatalog.Model, 0, len(choices))}
	for _, c := range choices {
		m := agentcatalog.Model{
			ID: c.ID, Name: c.Name, Default: c.Default, Company: company(c.ID),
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

// company is who makes a model agy runs, when it isn't Google: the phone asks
// consent per company.
func company(id string) string {
	switch {
	case strings.HasPrefix(id, "claude"):
		return "anthropic"
	case strings.HasPrefix(id, "gpt"):
		return "openai"
	}
	return ""
}

// settings is RepoGo's turn config as agy's session options: plan mode, else
// the permission mode as agy's own, and the thinking level, falling back to
// the next level down where a model has no Extra (xhigh).
func settings(cfg agent.TurnConfig) map[string][]string {
	mode := "default"
	switch {
	case cfg.Mode == "plan":
		mode = "plan"
	case cfg.PermissionMode == agent.PermissionAutoAcceptEdits:
		mode = "accept-edits"
	case cfg.PermissionMode == agent.PermissionFullAccess:
		mode = "auto"
	}
	out := map[string][]string{categoryMode: {mode}}
	switch cfg.ReasoningLevel {
	case "low", "medium", "high":
		out[categoryEffort] = []string{cfg.ReasoningLevel}
	case "xhigh", "max":
		out[categoryEffort] = []string{"xhigh", "high"}
	}
	return out
}

// allows is what a turn runs without asking: RepoGo's own tools, which agy
// names mcp_<server>_<tool>, and every tool in full access, where agy's
// auto mode still asks before what it can't undo.
func allows(cfg agent.TurnConfig, tool string) bool {
	return cfg.PermissionMode == agent.PermissionFullAccess || strings.HasPrefix(tool, "mcp_"+agent.ToolsServer+"_")
}

// systemPrompt is RepoGo's instructions as agy takes them on session/new.
func systemPrompt(text string) any {
	return map[string]any{"antigravity": map[string]any{"systemPrompt": map[string]string{"append": text}}}
}
