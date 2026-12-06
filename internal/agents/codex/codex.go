// Package codex owns OpenAI Codex: its install definition, app-server runner,
// rollout parsing, usage, hooks, MCP configuration and home resolution.
package codex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/binfetch"
	"github.com/repogoapp/host/internal/clitool"
	"github.com/repogoapp/host/internal/notify"
	"github.com/repogoapp/host/internal/session"
)

// definition is Codex's descriptor and install configuration, without the
// per-host paths New fills in.
func definition() agent.Provider {
	return agent.Provider{
		Company:    "openai",
		ResumeArgs: func(sessionID string) []string { return []string{"resume", sessionID} },
		Tool: clitool.Tool{
			Kind:     string(agent.KindCodex),
			Name:     "Codex",
			Category: clitool.CategoryAgent,
			Spec: clitool.Spec{
				Command:   "codex",
				Pkg:       "@openai/codex",
				Formula:   "codex",
				AuthPaths: []string{"auth.json"},
				APIKey:    apiKey(),
				Account:   codexAccount,
				// Where codexPackage links it (on Windows through the junction
				// clitool makes beside the versions); it updates by fetching again.
				NativePaths: []string{".local/bin/codex", ".local/share/codex-current/bin/codex"},
				// Codex's own installer: its standalone build, and the
				// daemon-only one, which leaves no link in ~/.local/bin.
				LinkFrom: []string{".codex/packages/standalone/current/bin/codex", ".codex/packages/app-server-daemon/current/bin/codex"},
				Release:  codexRelease,
				Package:  codexPackage,
				// ChatGPT's device code, which Codex polls for like gh does.
				LoginArgs:  []string{"login", "--device-auth"},
				LoginEnv:   []string{"NO_COLOR=1"},
				LoginRead:  codexLoginLine,
				LogoutArgs: []string{"logout"},
			},
		},
	}
}

func snakeCase(s string) string {
	var b strings.Builder
	for i, r := range s {
		if r >= 'A' && r <= 'Z' {
			if i > 0 {
				b.WriteByte('_')
			}
			r += 'a' - 'A'
		}
		b.WriteRune(r)
	}
	return b.String()
}

// codexRelease is Codex's own build for a system: one binary named after its
// target, in codex-<target>.tar.gz on the latest release (on Windows
// codex-<target>.exe.tar.gz, holding codex-<target>.exe).
func codexRelease(_ context.Context, goos, goarch string) (string, string, error) {
	arch := map[string]string{"arm64": "aarch64", "amd64": "x86_64"}[goarch]
	system := map[string]string{"linux": "unknown-linux-musl", "darwin": "apple-darwin", "windows": "pc-windows-msvc"}[goos]
	if arch == "" || system == "" {
		return "", "", fmt.Errorf("%w: codex on %s/%s", binfetch.ErrUnsupported, goos, goarch)
	}
	name := "codex-" + arch + "-" + system
	if goos == "windows" {
		name += ".exe"
	}
	return binfetch.Base + "/openai/codex/releases/latest/download/" + name + ".tar.gz", name, nil
}

// codexPackage is Codex's whole build for a system, codex-package-<target>:
// bin/codex with the helpers it runs beside it (bin/codex-code-mode-host,
// codex-resources/bwrap, codex-path/rg), which the lone binary lacks.
// Unpacked under ~/.local/share/codex/<tag>, as Claude keeps its versions.
func codexPackage(ctx context.Context, goos, goarch string) (clitool.Package, error) {
	_, target, err := codexRelease(ctx, goos, goarch)
	if err != nil {
		return clitool.Package{}, err
	}
	const repo = "openai/codex"
	tag, err := binfetch.Latest(ctx, repo)
	if err != nil {
		return clitool.Package{}, err
	}
	asset := "codex-package-" + strings.TrimSuffix(strings.TrimPrefix(target, "codex-"), ".exe") + ".tar.gz"
	url := binfetch.Base + "/" + repo + "/releases/download/" + tag + "/" + asset
	sum, err := binfetch.Digest(ctx, repo, tag, asset)
	if err != nil {
		return clitool.Package{URL: url}, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return clitool.Package{URL: url}, err
	}
	return clitool.Package{
		URL: url, SHA256: sum,
		Dir:   filepath.Join(home, ".local", "share", "codex", tag),
		Entry: filepath.Join("bin", "codex"),
	}, nil
}

// codexAccount reads the email and account claims of the ChatGPT id_token in
// auth.json, masking the email as it is read.
// Decoded, not verified: it names the account on a screen and grants nothing.
func codexAccount(path string) (*clitool.Account, string) {
	claims, ok := authClaims(path)
	if !ok || claims.Email == "" {
		return nil, ""
	}
	return &clitool.Account{Email: clitool.MaskEmail(claims.Email)},
		clitool.AccountKey(string(agent.KindCodex), claims.Auth.User, claims.Auth.Account)
}

// idClaims is what the host reads of the ChatGPT id_token.
type idClaims struct {
	Email string `json:"email"`
	// The account id is the workspace on Team plans, so the user id too.
	Auth struct {
		User    string `json:"chatgpt_user_id"`
		Account string `json:"chatgpt_account_id"`
	} `json:"https://api.openai.com/auth"`
}

// authClaims decodes the id_token in auth.json at path.
func authClaims(path string) (idClaims, bool) {
	var claims idClaims
	var file struct {
		Tokens struct {
			IDToken string `json:"id_token"`
		} `json:"tokens"`
	}
	if !clitool.ReadJSON(path, &file) {
		return claims, false
	}
	parts := strings.Split(file.Tokens.IDToken, ".")
	if len(parts) != 3 {
		return claims, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return claims, false
	}
	return claims, json.Unmarshal(payload, &claims) == nil
}

// Provider owns this host's runner and provider-specific capabilities.
type Provider struct {
	*runner
	sessions          *Sessions
	home, accountPath string
}

// New builds this host's Codex provider. A Root in deps (tests, the hermetic
// test host) puts CODEX_HOME under it instead of the user's own.
func New(deps agent.Dependencies) *Provider {
	home := defaultHome()
	if deps.Root != "" {
		home = filepath.Join(deps.Root, string(agent.KindCodex))
	}
	account := filepath.Join(home, "auth.json")
	r := &runner{deps: deps, executable: executable, home: home, tokens: &toolTokens{}}
	if deps.State != "" {
		r.tokens.path = filepath.Join(deps.State, "codex-tool-tokens.json")
	}
	// A test host's fake Codex has no background server to join.
	if deps.Root == "" {
		r.background = &background{home: home, executable: executable, log: deps.Log}
	}
	return &Provider{
		runner: r,
		home:   home, accountPath: account, sessions: NewSessions(home),
	}
}

// Name is what every screen calls it: "Codex".
func (p *Provider) Name() string { return definition().Tool.Name }

// Definition is the install configuration with this host's home and account
// paths, which the shared inventory installs, updates and signs in with.
func (p *Provider) Definition() agent.Provider {
	d := definition()
	d.Tool.Home = p.home
	d.Tool.AccountPath = p.accountPath
	// The background server keeps the tokens it started with: hand it the
	// new sign-in before the first chat fails on the old one.
	if b := p.runner.background; b != nil {
		d.Tool.Spec.AfterSignIn = func(ctx context.Context, _ string) { b.repairAuth(ctx, false) }
	}
	return d
}

// Sessions reads this host's Codex rollouts.
func (p *Provider) Sessions() session.Provider { return p.sessions }

// Hooks wires the helper into hooks.json in this host's Codex home.
func (p *Provider) Hooks() notify.Provider { return Hooks{Home: p.home, owns: p.runner.ownsTurn} }
