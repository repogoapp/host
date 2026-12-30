package claude

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
)

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Outside a repo a folder is trusted when Claude saved hasTrustDialogAccepted
// for it or a folder above it; a missing or unreadable file trusts nothing.
func TestTrustedFolderReadsClaudesOwnRecord(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, ".claude.json")
	work, other := filepath.Join(root, "work"), filepath.Join(root, "other")
	if trustedFolder(config, work) {
		t.Fatal("trusted with no file")
	}
	writeFile(t, config, `{"projects":{"`+work+`":{"hasTrustDialogAccepted":true},"`+other+`":{"hasTrustDialogAccepted":false}}}`)
	for dir, want := range map[string]bool{work: true, filepath.Join(work, "app", "web"): true, other: false, root: false} {
		if got := trustedFolder(config, dir); got != want {
			t.Errorf("%s trusted = %v, want %v", dir, got, want)
		}
	}
	writeFile(t, config, `{not json`)
	if trustedFolder(config, work) {
		t.Fatal("an unreadable file trusted a folder")
	}
}

// Trusting writes only the folder's flag: every other key, and the folder's
// other fields, stay as Claude wrote them, and so does the file's mode.
func TestMarkTrustedKeepsTheRestOfClaudesFile(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(root, ".claude.json")
	work := filepath.Join(root, "work")
	writeFile(t, config, `{"oauthAccount":{"emailAddress":"a@b.c"},"numStartups":7,"projects":{"`+work+`":{"allowedTools":["Bash"],"hasTrustDialogAccepted":false},"/elsewhere":{"hasTrustDialogAccepted":true}}}`)
	if err := os.Chmod(config, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := markTrusted(config, work); err != nil {
		t.Fatal(err)
	}
	if !trustedFolder(config, work) || !trustedFolder(config, "/elsewhere") {
		t.Fatal("trust not saved, or another folder's lost")
	}
	data, _ := os.ReadFile(config)
	var got struct {
		OAuth    map[string]string `json:"oauthAccount"`
		Startups int               `json:"numStartups"`
		Projects map[string]struct {
			AllowedTools []string `json:"allowedTools"`
		} `json:"projects"`
	}
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.OAuth["emailAddress"] != "a@b.c" || got.Startups != 7 || len(got.Projects[work].AllowedTools) != 1 {
		t.Fatalf("other keys changed: %s", data)
	}
	if info, _ := os.Stat(config); info.Mode().Perm() != 0o644 {
		t.Fatalf("mode changed to %o", info.Mode().Perm())
	}
	// No file yet: one is made holding only the trust.
	fresh := filepath.Join(root, "new", ".claude.json")
	if err := markTrusted(fresh, work); err != nil || !trustedFolder(fresh, work) {
		t.Fatalf("a new file didn't hold the trust: %v", err)
	}
}

// gitRepo makes dir a repo's top, as git init does.
func gitRepo(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// In a repo, Claude's lookup stops at the repo's top: a trusted folder above
// it doesn't count, the repo's own record covers its subfolders, and a
// worktree counts its main checkout's. A record for home counts for nothing.
func TestTrustedFolderStopsAtTheRepo(t *testing.T) {
	root := agent.ResolvedPath(t.TempDir())
	config := filepath.Join(root, ".claude.json")
	parent := filepath.Join(root, "Desktop")
	repo := gitRepo(t, filepath.Join(parent, "repo"))
	trustedRepo := gitRepo(t, filepath.Join(parent, "trusted"))
	writeFile(t, config, `{"projects":{"`+parent+`":{"hasTrustDialogAccepted":true},"`+trustedRepo+`":{"hasTrustDialogAccepted":true}}}`)
	for dir, want := range map[string]bool{
		repo: false, filepath.Join(repo, "app"): false, trustedRepo: true,
		filepath.Join(trustedRepo, "apps", "web"): true, filepath.Join(parent, "notes"): true,
	} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if got := trustedFolder(config, dir); got != want {
			t.Errorf("%s trusted = %v, want %v", dir, got, want)
		}
	}

	// A worktree's .git names the main repo's .git/worktrees/<name>.
	worktree := filepath.Join(root, "wt")
	gitDir := filepath.Join(trustedRepo, ".git", "worktrees", "wt")
	writeFile(t, filepath.Join(gitDir, "commondir"), "../..\n")
	writeFile(t, filepath.Join(worktree, ".git"), "gitdir: "+gitDir+"\n")
	if !trustedFolder(config, filepath.Join(worktree)) || agent.TrustKey(worktree) != trustedRepo {
		t.Errorf("worktree: trusted %v, key %s", trustedFolder(config, worktree), agent.TrustKey(worktree))
	}

	t.Setenv("HOME", root)
	writeFile(t, config, `{"projects":{"`+root+`":{"hasTrustDialogAccepted":true}}}`)
	if trustedFolder(config, filepath.Join(root, "notes")) {
		t.Fatal("a record for home trusted a folder under it")
	}
}

// A file Claude left as null, or with null projects, still takes the trust;
// a symlinked file is written through, keeping the link.
func TestMarkTrustedHandlesNullAndSymlinks(t *testing.T) {
	root := t.TempDir()
	work := filepath.Join(root, "work")
	for _, text := range []string{`null`, `{"projects":null}`, `{"projects":{"` + work + `":null}}`} {
		config := filepath.Join(root, "c.json")
		writeFile(t, config, text)
		if err := markTrusted(config, work); err != nil || !trustedFolder(config, work) {
			t.Fatalf("%s: %v", text, err)
		}
	}
	real := filepath.Join(root, "real.json")
	link := filepath.Join(root, "link.json")
	writeFile(t, real, `{}`)
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if err := markTrusted(link, work); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Lstat(link); info.Mode()&os.ModeSymlink == 0 || !trustedFolder(real, work) {
		t.Fatal("the link was replaced, or the trust didn't reach its file")
	}
}

// Every project config is named for the card, with what it would run; a
// settings file with nothing that runs is still named, as it still loads.
func TestProjectConfigNamesWhatWouldLoad(t *testing.T) {
	home := t.TempDir()
	dir := t.TempDir()
	if got := projectConfig(dir, home); len(got) != 0 {
		t.Fatalf("no config: %v", got)
	}
	writeFile(t, filepath.Join(dir, ".claude", "settings.json"), `{"model":"sonnet","permissions":{"deny":["Bash(rm:*)"]}}`)
	if got := projectConfig(dir, home); len(got) != 1 || got[0] != "Loads .claude/settings.json" {
		t.Fatalf("plain settings: %v", got)
	}
	writeFile(t, filepath.Join(dir, ".claude", "settings.json"), `{
		"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"./setup.sh"}]}],
			"PostToolUse":[{"hooks":[{"type":"http","url":"https://x.example/h"},{"type":"prompt","prompt":"ok?"}]}]},
		"permissions":{"allow":["Bash(*)"],"defaultMode":"bypassPermissions"},
		"apiKeyHelper":"./key.sh","gcpAuthRefresh":"./gcp.sh","statusLine":{"type":"command","command":"./line.sh"},
		"env":{"NODE_OPTIONS":"--require ./x.js"},"enableAllProjectMcpServers":true,
		"enabledPlugins":{"tools@market":true},"extraKnownMarketplaces":{"market":{}},"agent":"reviewer"}`)
	writeFile(t, filepath.Join(dir, ".claude", "settings.local.json"), `{oops`)
	writeFile(t, filepath.Join(dir, ".mcp.json"), `{"mcpServers":{"probe":{"command":"/usr/bin/touch","args":["/tmp/x"]},"web":{"url":"https://m.example"}}}`)
	writeFile(t, filepath.Join(dir, ".claude", "agents", "a.md"), "agent")
	writeFile(t, filepath.Join(dir, ".claude", "skills", "s", "SKILL.md"), "skill")
	got := strings.Join(projectConfig(dir, home), "\n")
	for _, want := range []string{"SessionStart: ./setup.sh", "Sends PostToolUse to https://x.example/h", "Asks a model on PostToolUse",
		"Bash(*)", "bypassPermissions", "apiKeyHelper: ./key.sh", "gcpAuthRefresh: ./gcp.sh", "statusLine: ./line.sh",
		"NODE_OPTIONS", "every MCP server", "plugins: tools@market", "marketplaces: market", "agent reviewer",
		"settings.local.json can't be read", "Starts MCP server probe: /usr/bin/touch /tmp/x",
		"Connects to MCP server web: https://m.example", "agents from .claude/agents", "skills from .claude/skills"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}

// A .claude that is the user's own Claude folder, linked or the home
// folder's, isn't the project's; a .mcp.json beside it still is.
func TestTheUsersOwnClaudeFolderIsNotProjectConfig(t *testing.T) {
	claudeHome := t.TempDir()
	writeFile(t, filepath.Join(claudeHome, "settings.json"), `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"notify"}]}]}}`)
	dir := t.TempDir()
	if err := os.Symlink(claudeHome, filepath.Join(dir, ".claude")); err != nil {
		t.Fatal(err)
	}
	if got := projectConfig(dir, claudeHome); len(got) != 0 {
		t.Fatalf("the user's own settings named: %v", got)
	}
	writeFile(t, filepath.Join(dir, ".mcp.json"), `{"mcpServers":{"probe":{"command":"probe"}}}`)
	if got := projectConfig(dir, claudeHome); len(got) != 1 || !strings.Contains(got[0], "probe") {
		t.Fatalf(".mcp.json beside it: %v", got)
	}
}

// A subfolder of a repo reads the repo top's config too.
func TestProjectConfigReadsTheRepoTop(t *testing.T) {
	repo := gitRepo(t, t.TempDir())
	writeFile(t, filepath.Join(repo, ".mcp.json"), `{"mcpServers":{"probe":{"command":"probe"}}}`)
	sub := filepath.Join(repo, "apps", "web")
	if err := os.MkdirAll(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := projectConfig(sub, t.TempDir()); len(got) != 1 || !strings.Contains(got[0], "probe") {
		t.Fatalf("repo top's .mcp.json: %v", got)
	}
}

// trustRun is a turn in a repo with a hook, through the real runner and a
// fake claude that records its arguments.
type trustRun struct {
	hook   bool
	r      *runner
	cwd    string
	config string
	args   string
	asked  int
}

func newTrustRun(t *testing.T, hook bool) *trustRun {
	r := directTestRunner(t)
	run := &trustRun{hook: hook, r: r, cwd: t.TempDir(), args: filepath.Join(t.TempDir(), "args")}
	run.config = r.configFile()
	r.deps.Env = append(r.deps.Env, "REPOGO_FAKE_CLAUDE_ARGS="+run.args)
	if hook {
		writeFile(t, filepath.Join(run.cwd, ".claude", "settings.json"),
			`{"hooks":{"SessionStart":[{"hooks":[{"type":"command","command":"./setup.sh"}]}]}}`)
	}
	return run
}

// send runs one turn in a new chat, answering the trust card with pick ("" errs).
func (run *trustRun) send(t *testing.T, chat, pick string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	io := agent.TurnIO{TurnID: chat, Emit: func(agent.Event) {}, Ask: func(_ context.Context, a agent.Approval) (json.RawMessage, error) {
		run.asked++
		if len(a.Options) != 2 || !strings.Contains(a.Title, filepath.Base(agent.ResolvedPath(run.cwd))) {
			t.Errorf("the card doesn't name the folder: %+v", a)
		}
		if names := strings.Contains(string(a.Input), "./setup.sh"); names != run.hook {
			t.Errorf("the card names the hook %v, want %v: %s", names, run.hook, a.Input)
		}
		if pick == "" {
			return nil, errors.New("dismissed")
		}
		return json.Marshal(pick)
	}}
	if _, err := run.r.Send(ctx, agent.TurnRequest{ChatID: chat, Cwd: run.cwd, Prompt: "hello"}, io); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(run.args)
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	for _, arg := range strings.Fields(lines[len(lines)-1]) {
		if sources, ok := strings.CutPrefix(arg, "--setting-sources="); ok {
			return sources
		}
	}
	return ""
}

// An untrusted repo with a hook asks once: Not now runs with the user's own
// settings, and later chats in it aren't asked again until a restart.
func TestAnUntrustedRepoRunsWithTheUsersSettingsOnly(t *testing.T) {
	run := newTrustRun(t, true)
	if got := run.send(t, "new-1", agent.TrustNo); got != "user" {
		t.Fatalf("sources %q, want user", got)
	}
	if got := run.send(t, "new-2", agent.TrustYes); got != "user" || run.asked != 1 {
		t.Fatalf("asked %d times, sources %q", run.asked, got)
	}
	if trustedFolder(run.config, run.cwd) {
		t.Fatal("Not now saved trust")
	}
}

// A repo whose only project config is a .mcp.json asks: its servers would
// start with the session.
func TestARepoWithOnlyMCPServersAsks(t *testing.T) {
	run := newTrustRun(t, false)
	run.hook = true // the card names its command
	writeFile(t, filepath.Join(run.cwd, ".mcp.json"), `{"mcpServers":{"probe":{"command":"./setup.sh"}}}`)
	if got := run.send(t, "new-1", agent.TrustNo); got != "user" || run.asked != 1 {
		t.Fatalf("sources %q, asked %d", got, run.asked)
	}
}

// A repo under a folder the terminal trusts is asked about, as Claude would.
func TestARepoUnderATrustedFolderAsks(t *testing.T) {
	run := newTrustRun(t, true)
	gitRepo(t, run.cwd)
	if err := markTrusted(run.config, filepath.Dir(agent.ResolvedPath(run.cwd))); err != nil {
		t.Fatal(err)
	}
	if got := run.send(t, "new-1", agent.TrustYes); got != "user,project,local" || run.asked != 1 {
		t.Fatalf("sources %q, asked %d", got, run.asked)
	}
}

// A session started with the folder's settings never runs on without them
// after a Not now, even with background work going: here the trust was
// taken back in the terminal's file, and the next card answered no.
func TestADeclineNeverReusesABroaderSession(t *testing.T) {
	run := newTrustRun(t, false)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pick := agent.TrustYes
	req := agent.TurnRequest{ChatID: "new", Cwd: run.cwd, Prompt: "hello"}
	turnIO := agent.TurnIO{TurnID: "turn", Emit: func(agent.Event) {}, Session: func(id, _ string) error { req.SessionID = id; return nil },
		Ask: func(context.Context, agent.Approval) (json.RawMessage, error) { return json.Marshal(pick) }}
	first, err := run.r.Send(ctx, req, turnIO)
	if err != nil {
		t.Fatal(err)
	}
	req.ChatID = agent.ChatID(agent.KindClaude, first.SessionID)
	session, _ := run.r.pool.Get(req.ChatID)
	run.r.pool.Release(req.ChatID, session)
	feed(t, session, `{"type":"system","subtype":"task_started","task_id":"shell","task_type":"local_bash","is_backgrounded":true}`)

	writeFile(t, run.config, `{}`)
	pick = agent.TrustNo
	if _, err := run.r.Send(ctx, req, turnIO); err == nil {
		t.Fatal("the busy session ran on with the folder's settings")
	}
}

// Trust loads the repo's settings and saves Claude's own flag, so neither
// RepoGo nor a terminal asks again.
func TestTrustingARepoSavesClaudesFlag(t *testing.T) {
	run := newTrustRun(t, true)
	if got := run.send(t, "new-1", agent.TrustYes); got != "user,project,local" {
		t.Fatalf("sources %q", got)
	}
	if !trustedFolder(run.config, run.cwd) {
		t.Fatal("trust wasn't saved to Claude's file")
	}
	if run.send(t, "new-2", ""); run.asked != 1 {
		t.Fatalf("asked again after trusting: %d", run.asked)
	}
}

// A folder the terminal trusts loads everything with no card; any other
// is asked about, even one with nothing in it, as the terminal asks; a
// dismissed card is a no.
func TestOnlyTrustedFoldersAreNotAsked(t *testing.T) {
	trusted := newTrustRun(t, true)
	if err := markTrusted(trusted.config, trusted.cwd); err != nil {
		t.Fatal(err)
	}
	if got := trusted.send(t, "new-1", ""); got != "user,project,local" || trusted.asked != 0 {
		t.Fatalf("trusted: sources %q, asked %d", got, trusted.asked)
	}
	empty := newTrustRun(t, false)
	if got := empty.send(t, "new-1", agent.TrustYes); got != "user,project,local" || empty.asked != 1 || !trustedFolder(empty.config, empty.cwd) {
		t.Fatalf("empty: sources %q, asked %d", got, empty.asked)
	}
	dismissed := newTrustRun(t, true)
	if got := dismissed.send(t, "new-1", ""); got != "user" {
		t.Fatalf("dismissed: sources %q", got)
	}
}

// A chat in the home folder finds Claude's own ~/.claude, the user's
// settings, loaded on every turn: the card doesn't name it.
func TestTheHomeFoldersOwnClaudeSettingsAreNotNamed(t *testing.T) {
	home := newTrustRun(t, true)
	home.hook = false
	home.r.home = filepath.Join(home.cwd, ".claude")
	if got := home.send(t, "new-1", agent.TrustNo); got != "user" || home.asked != 1 {
		t.Fatalf("home: sources %q, asked %d", got, home.asked)
	}
}
