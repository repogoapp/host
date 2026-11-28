package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func mkdir(t *testing.T, path string) string {
	t.Helper()
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

// Trust is looked up as the agents look it up: in a repo, up to its top and
// at a worktree's main checkout; outside one, any folder above; never home.
func TestTrustedByStopsAtTheRepo(t *testing.T) {
	root := ResolvedPath(t.TempDir())
	parent := mkdir(t, filepath.Join(root, "Desktop"))
	repo := filepath.Join(parent, "repo")
	trustedRepo := filepath.Join(parent, "trusted")
	mkdir(t, filepath.Join(repo, ".git"))
	mkdir(t, filepath.Join(trustedRepo, ".git"))
	saved := map[string]bool{parent: true, trustedRepo: true}
	for dir, want := range map[string]bool{
		repo: false, mkdir(t, filepath.Join(repo, "app")): false, trustedRepo: true,
		mkdir(t, filepath.Join(trustedRepo, "apps", "web")): true, mkdir(t, filepath.Join(parent, "notes")): true,
	} {
		if got := TrustedBy(saved, dir); got != want {
			t.Errorf("%s trusted = %v, want %v", dir, got, want)
		}
	}

	worktree := mkdir(t, filepath.Join(root, "wt"))
	gitDir := mkdir(t, filepath.Join(trustedRepo, ".git", "worktrees", "wt"))
	if err := os.WriteFile(filepath.Join(gitDir, "commondir"), []byte("../..\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !TrustedBy(saved, worktree) || TrustKey(worktree) != trustedRepo {
		t.Errorf("worktree: trusted %v, key %s", TrustedBy(saved, worktree), TrustKey(worktree))
	}

	t.Setenv("HOME", root)
	if TrustedBy(map[string]bool{root: true}, mkdir(t, filepath.Join(root, "loose"))) {
		t.Fatal("a record for home trusted a folder under it")
	}
}

// The card names the agent and the folder, and carries the list only when
// there is one.
func TestTrustApproval(t *testing.T) {
	a := TrustApproval("turn", "Codex", "hiii", nil)
	if a.Title != "Codex may read, edit and run files in hiii. Trust this folder?" || a.Input != nil || len(a.Options) != 2 {
		t.Fatalf("%+v", a)
	}
	if a := TrustApproval("turn", "Claude", "x", []string{"Loads .mcp.json"}); !strings.Contains(string(a.Input), "Loads .mcp.json") {
		t.Fatalf("list missing: %s", a.Input)
	}
}
