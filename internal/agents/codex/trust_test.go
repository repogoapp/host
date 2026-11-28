package codex

import (
	"context"
	"encoding/json"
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

// config.toml's trust is read as Codex writes it, and a Trust is written
// into it without touching any other line: a new table at the end, or the
// folder's own table when it has one.
func TestTrustLevelsInConfigToml(t *testing.T) {
	root := agent.ResolvedPath(t.TempDir())
	config := filepath.Join(root, "config.toml")
	work, other := filepath.Join(root, "work"), filepath.Join(root, "other")
	writeFile(t, config, `model = "gpt-6" # mine

[mcp_servers.docs]
url = "https://docs.example"

[projects."`+other+`"]
trust_level = "untrusted" # said no
`)
	if trustedFolder(config, work) || trustedFolder(config, other) {
		t.Fatal("trusted before a Trust")
	}
	if err := markTrusted(config, work); err != nil {
		t.Fatal(err)
	}
	if err := markTrusted(config, other); err != nil {
		t.Fatal(err)
	}
	if !trustedFolder(config, work) || !trustedFolder(config, filepath.Join(work, "app")) || !trustedFolder(config, other) {
		t.Fatal("a Trust wasn't read back")
	}
	data, _ := os.ReadFile(config)
	text := string(data)
	for _, want := range []string{`model = "gpt-6" # mine`, "[mcp_servers.docs]", `url = "https://docs.example"`} {
		if !strings.Contains(text, want) {
			t.Errorf("lost %q:\n%s", want, text)
		}
	}
	if strings.Count(text, `[projects."`+other+`"]`) != 1 || strings.Contains(text, "untrusted") {
		t.Fatalf("the folder's own table wasn't updated in place:\n%s", text)
	}

	// A repo under a trusted folder is its own, as Codex looks it up.
	repo := filepath.Join(work, "repo")
	writeFile(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n")
	if trustedFolder(config, repo) {
		t.Fatal("a trusted parent covered a repo under it")
	}

	// No file yet: one is made holding only the trust.
	fresh := filepath.Join(root, "new", "config.toml")
	if err := os.MkdirAll(filepath.Dir(fresh), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := markTrusted(fresh, work); err != nil || !trustedFolder(fresh, work) {
		t.Fatalf("a new file didn't hold the trust: %v", err)
	}
}

// trustTurn runs one turn in cwd, answering the trust card with pick, and
// counts the cards.
func trustTurn(t *testing.T, r *runner, req agent.TurnRequest, pick string, asked *int) agent.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	io := agent.TurnIO{TurnID: "turn", Emit: func(agent.Event) {}, Ask: func(_ context.Context, a agent.Approval) (json.RawMessage, error) {
		if !strings.HasPrefix(a.CallID, "trust:") {
			t.Fatalf("unexpected approval %+v", a)
		}
		if !strings.HasPrefix(a.Title, "Codex may read, edit and run files in ") {
			t.Errorf("title %q", a.Title)
		}
		*asked++
		return json.Marshal(pick)
	}}
	result, err := r.Send(ctx, req, io)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// A folder Codex doesn't trust is asked about once: Trust saves it in
// config.toml and reopens the thread on the next turn, so Codex reads the
// folder's own config; later turns aren't asked.
func TestCodexTrustIsSavedAndReopensTheThread(t *testing.T) {
	r := testRunner(t)
	cwd := t.TempDir()
	writeFile(t, filepath.Join(cwd, ".codex", "config.toml"), "[mcp_servers.probe]\ncommand = \"probe\"\n")
	asked := 0
	req := agent.TurnRequest{ChatID: "new", Cwd: cwd, Prompt: "hello"}
	first := trustTurn(t, r, req, agent.TrustYes, &asked)
	if asked != 1 || !trustedFolder(r.configFile(), cwd) {
		t.Fatalf("asked %d, saved %v", asked, trustedFolder(r.configFile(), cwd))
	}
	req.ChatID, req.SessionID = agent.ChatID(agent.KindCodex, first.SessionID), first.SessionID
	opened, _ := r.pool.Get(req.ChatID)
	r.pool.Release(req.ChatID, opened)
	trustTurn(t, r, req, "", &asked)
	reopened, _ := r.pool.Get(req.ChatID)
	r.pool.Release(req.ChatID, reopened)
	if asked != 1 || reopened == opened {
		t.Fatalf("asked %d, thread reopened %v", asked, reopened != opened)
	}
}

// Not now saves nothing and isn't asked again until a restart; a folder
// Codex already trusts is never asked about.
func TestCodexNotNowAndTrustedFolders(t *testing.T) {
	r := testRunner(t)
	cwd := t.TempDir()
	asked := 0
	first := trustTurn(t, r, agent.TurnRequest{ChatID: "new", Cwd: cwd, Prompt: "hello"}, agent.TrustNo, &asked)
	trustTurn(t, r, agent.TurnRequest{ChatID: agent.ChatID(agent.KindCodex, first.SessionID), SessionID: first.SessionID,
		Cwd: cwd, Prompt: "hello"}, agent.TrustYes, &asked)
	if asked != 1 || trustedFolder(r.configFile(), cwd) {
		t.Fatalf("asked %d, saved %v", asked, trustedFolder(r.configFile(), cwd))
	}
	r = testRunner(t)
	trusted := t.TempDir()
	if err := markTrusted(r.configFile(), agent.TrustKey(trusted)); err != nil {
		t.Fatal(err)
	}
	trustTurn(t, r, agent.TurnRequest{ChatID: "new", Cwd: trusted, Prompt: "hello"}, "", &asked)
	if asked != 1 {
		t.Fatalf("a trusted folder was asked about: %d", asked)
	}
}
