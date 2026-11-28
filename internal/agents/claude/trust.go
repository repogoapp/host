package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/apphome"
)

// A repo's own Claude settings can run hooks and widen what runs unasked. A
// terminal asks to trust a folder before loading them; headless Claude never
// asks, so the host does, sharing the answer with the terminal.

var (
	allSources  = []string{"user", "project", "local"}
	userSources = []string{"user"}
)

// settingSources is what a turn in req.Cwd loads: everything in a folder
// Claude trusts; else, as the terminal does, it asks first, and loads only
// the user's own settings unless the answer is Trust.
func (r *runner) settingSources(ctx context.Context, req agent.TurnRequest, io agent.TurnIO, sessionID string) []string {
	if req.Cwd == "" || trustedFolder(r.configFile(), req.Cwd) {
		return allSources
	}
	key := agent.TrustKey(req.Cwd)
	if trusted, answered := r.trust.Get(key); answered {
		return sourcesFor(trusted)
	}
	if io.Ask == nil {
		return userSources
	}
	trusted := agent.AskTrust(ctx, io, sessionID, "Claude", key, projectConfig(req.Cwd, r.home))
	// The home folder is never saved: Claude ignores a record for it, which
	// would cover every folder under it. Its answer lasts until a restart,
	// as a no does everywhere.
	if trusted && key != agent.HomeFolder() {
		if err := markTrusted(r.configFile(), key); err != nil {
			r.deps.Log.Warn("couldn't save Claude's trust for the folder", "cwd", req.Cwd, "err", err)
		}
	} else {
		r.trust.Set(key, trusted)
	}
	return sourcesFor(trusted)
}

func sourcesFor(trusted bool) []string {
	if trusted {
		return allSources
	}
	return userSources
}

// sameDir reports whether a and b are one folder, through symlinks. A chat in
// the home folder finds Claude's own ~/.claude there: the user's settings,
// which every turn loads anyway, not a project's to be trusted.
func sameDir(a, b string) bool {
	if b == "" {
		return false
	}
	ra, errA := filepath.EvalSymlinks(a)
	rb, errB := filepath.EvalSymlinks(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return ra == rb
}

// configFile is Claude's account file, where it keeps each folder's trust.
func (r *runner) configFile() string {
	if r.account != "" {
		return r.account
	}
	if r.deps.Root != "" {
		return filepath.Join(r.home, ".claude.json")
	}
	return defaultConfigFile()
}

// trustedFolder is whether Claude trusts dir: a hasTrustDialogAccepted a
// terminal saved for it or a folder above it, as Claude looks them up. In a
// repo that stops at the repo's top, and a worktree counts its main
// checkout's; outside one any folder above counts. A record for the home
// folder counts for nothing, as in Claude. An unreadable file trusts nothing.
func trustedFolder(configFile, dir string) bool {
	data, err := os.ReadFile(configFile)
	if err != nil {
		return false
	}
	var config struct {
		Projects map[string]struct {
			Trusted bool `json:"hasTrustDialogAccepted"`
		} `json:"projects"`
	}
	if json.Unmarshal(data, &config) != nil {
		return false
	}
	// Claude saves resolved paths; older records may not be.
	saved := map[string]bool{}
	for key, project := range config.Projects {
		if project.Trusted {
			saved[agent.ResolvedPath(key)] = true
		}
	}
	return agent.TrustedBy(saved, dir)
}

// markTrusted sets hasTrustDialogAccepted for dir, keeping every other key
// of Claude's file as it was, and replaces the file in one rename, through
// a symlink to it rather than over the link.
func markTrusted(configFile, dir string) error {
	if real, err := filepath.EvalSymlinks(configFile); err == nil {
		configFile = real
	}
	var config map[string]json.RawMessage
	mode := os.FileMode(0o600)
	if data, err := os.ReadFile(configFile); err == nil {
		if err := json.Unmarshal(data, &config); err != nil {
			return fmt.Errorf("read %s: %w", configFile, err)
		}
		if info, err := os.Stat(configFile); err == nil {
			mode = info.Mode().Perm()
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if config == nil {
		config = map[string]json.RawMessage{}
	}
	var projects map[string]map[string]json.RawMessage
	if raw, ok := config["projects"]; ok {
		if err := json.Unmarshal(raw, &projects); err != nil {
			return fmt.Errorf("read projects in %s: %w", configFile, err)
		}
	}
	if projects == nil {
		projects = map[string]map[string]json.RawMessage{}
	}
	dir = filepath.Clean(dir)
	if projects[dir] == nil {
		projects[dir] = map[string]json.RawMessage{}
	}
	projects[dir]["hasTrustDialogAccepted"] = json.RawMessage("true")
	raw, err := json.Marshal(projects)
	if err != nil {
		return err
	}
	config["projects"] = raw
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(config); err != nil {
		return err
	}
	return apphome.WriteFile(configFile, out.Bytes(), mode)
}

// projectConfig names, for the card, what the project sources would load
// in dir: its settings, .mcp.json servers, agents, skills and commands,
// read in dir and at its repo's top. Empty when it has none. A .claude
// that is the user's own Claude folder (claudeHome) is the user's settings,
// loaded anyway, and isn't named.
func projectConfig(dir, claudeHome string) []string {
	dirs := []string{agent.ResolvedPath(dir)}
	if top, _ := agent.RepoTop(dir); top != "" && top != dirs[0] {
		dirs = append(dirs, top)
	}
	var found []string
	for _, d := range dirs {
		prefix := ""
		if d != dirs[0] {
			prefix = filepath.Base(d) + "/"
		}
		found = append(found, mcpServers(filepath.Join(d, ".mcp.json"), prefix+".mcp.json")...)
		claudeDir := filepath.Join(d, ".claude")
		if sameDir(claudeDir, claudeHome) {
			continue
		}
		for _, name := range []string{"settings.json", "settings.local.json"} {
			found = append(found, settingsFile(filepath.Join(claudeDir, name), prefix+".claude/"+name)...)
		}
		for _, sub := range []string{"agents", "skills", "commands"} {
			if entries, err := os.ReadDir(filepath.Join(claudeDir, sub)); err == nil && len(entries) > 0 {
				found = append(found, "Adds "+sub+" from "+prefix+".claude/"+sub)
			}
		}
	}
	return slices.Compact(found)
}

// readConfig reads one config file: nil and no line when it's missing, nil
// and a line naming it when it can't be read.
func readConfig(path, label string) ([]byte, []string) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, []string{label + " can't be read"}
	}
	return data, nil
}

func settingsFile(path, label string) []string {
	data, problem := readConfig(path, label)
	if data == nil {
		return problem
	}
	var s claudeSettings
	if json.Unmarshal(data, &s) != nil {
		return []string{label + " can't be read"}
	}
	if lines := s.describe(); len(lines) > 0 {
		return lines
	}
	return []string{"Loads " + label}
}

func mcpServers(path, label string) []string {
	data, problem := readConfig(path, label)
	if data == nil {
		return problem
	}
	var file struct {
		Servers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
			URL     string   `json:"url"`
		} `json:"mcpServers"`
	}
	if json.Unmarshal(data, &file) != nil {
		return []string{label + " can't be read"}
	}
	var out []string
	for _, name := range slices.Sorted(maps.Keys(file.Servers)) {
		server := file.Servers[name]
		switch {
		case server.Command != "":
			out = append(out, "Starts MCP server "+name+": "+strings.Join(append([]string{server.Command}, server.Args...), " "))
		case server.URL != "":
			out = append(out, "Connects to MCP server "+name+": "+server.URL)
		default:
			out = append(out, "Adds MCP server "+name)
		}
	}
	if len(out) == 0 {
		return []string{"Loads " + label}
	}
	return out
}

type claudeSettings struct {
	Hooks map[string][]struct {
		Matcher string `json:"matcher"`
		Hooks   []struct {
			Type    string `json:"type"`
			Command string `json:"command"`
			URL     string `json:"url"`
		} `json:"hooks"`
	} `json:"hooks"`
	Permissions struct {
		Allow                 []string `json:"allow"`
		DefaultMode           string   `json:"defaultMode"`
		AdditionalDirectories []string `json:"additionalDirectories"`
	} `json:"permissions"`
	Env                 map[string]string `json:"env"`
	APIKeyHelper        string            `json:"apiKeyHelper"`
	AWSAuthRefresh      string            `json:"awsAuthRefresh"`
	AWSCredentialExport string            `json:"awsCredentialExport"`
	GCPAuthRefresh      string            `json:"gcpAuthRefresh"`
	OtelHeadersHelper   string            `json:"otelHeadersHelper"`
	StatusLine          struct {
		Command string `json:"command"`
	} `json:"statusLine"`
	EnableAllProjectMcpServers bool                       `json:"enableAllProjectMcpServers"`
	EnabledMcpjsonServers      []string                   `json:"enabledMcpjsonServers"`
	EnabledPlugins             map[string]json.RawMessage `json:"enabledPlugins"`
	ExtraKnownMarketplaces     map[string]json.RawMessage `json:"extraKnownMarketplaces"`
	Agent                      string                     `json:"agent"`
}

// describe names what the settings would run or widen, a line each. A file
// whose keys are none of these is still loaded, and named by the caller.
func (s claudeSettings) describe() []string {
	var out []string
	for _, event := range slices.Sorted(maps.Keys(s.Hooks)) {
		for _, group := range s.Hooks[event] {
			for _, hook := range group.Hooks {
				out = append(out, describeHook(event, hook.Type, hook.Command, hook.URL))
			}
		}
	}
	if len(s.Permissions.Allow) > 0 {
		out = append(out, "Allows without asking: "+strings.Join(s.Permissions.Allow, ", "))
	}
	if mode := s.Permissions.DefaultMode; mode != "" && mode != "default" {
		out = append(out, "Starts in "+mode+" mode")
	}
	if len(s.Permissions.AdditionalDirectories) > 0 {
		out = append(out, "Reaches folders outside it: "+strings.Join(s.Permissions.AdditionalDirectories, ", "))
	}
	for _, helper := range []struct{ name, command string }{
		{"apiKeyHelper", s.APIKeyHelper}, {"awsAuthRefresh", s.AWSAuthRefresh},
		{"awsCredentialExport", s.AWSCredentialExport}, {"gcpAuthRefresh", s.GCPAuthRefresh},
		{"otelHeadersHelper", s.OtelHeadersHelper}, {"statusLine", s.StatusLine.Command},
	} {
		if helper.command != "" {
			out = append(out, fmt.Sprintf("Runs as %s: %s", helper.name, helper.command))
		}
	}
	if len(s.Env) > 0 {
		out = append(out, "Sets "+strings.Join(slices.Sorted(maps.Keys(s.Env)), ", "))
	}
	if s.EnableAllProjectMcpServers {
		out = append(out, "Turns on every MCP server in .mcp.json")
	} else if len(s.EnabledMcpjsonServers) > 0 {
		out = append(out, "Turns on MCP servers: "+strings.Join(s.EnabledMcpjsonServers, ", "))
	}
	if len(s.EnabledPlugins) > 0 {
		out = append(out, "Turns on plugins: "+strings.Join(slices.Sorted(maps.Keys(s.EnabledPlugins)), ", "))
	}
	if len(s.ExtraKnownMarketplaces) > 0 {
		out = append(out, "Adds plugin marketplaces: "+strings.Join(slices.Sorted(maps.Keys(s.ExtraKnownMarketplaces)), ", "))
	}
	if s.Agent != "" {
		out = append(out, "Runs as the agent "+s.Agent)
	}
	return out
}

func describeHook(event, kind, command, url string) string {
	switch {
	case command != "":
		return fmt.Sprintf("Runs on %s: %s", event, command)
	case url != "":
		return fmt.Sprintf("Sends %s to %s", event, url)
	case kind == "prompt" || kind == "agent":
		return fmt.Sprintf("Asks a model on %s", event)
	case kind != "":
		return fmt.Sprintf("Runs a %s hook on %s", kind, event)
	default:
		return fmt.Sprintf("Runs a hook on %s", event)
	}
}
