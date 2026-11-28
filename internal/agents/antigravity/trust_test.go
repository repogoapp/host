package antigravity

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/agent"
)

// askWith is a turn's io whose trust card answers pick, counting the cards.
func askWith(t *testing.T, pick string, asked *int) agent.TurnIO {
	return agent.TurnIO{TurnID: "turn", Ask: func(_ context.Context, a agent.Approval) (json.RawMessage, error) {
		if !strings.HasPrefix(a.Title, "Antigravity may read, edit and run files in ") {
			t.Errorf("title %q", a.Title)
		}
		*asked++
		return json.Marshal(pick)
	}}
}

// Every untrusted folder is asked about. Trust is kept in the host's file,
// so the folder isn't asked about again, even by a new host.
func TestAntigravityTrustIsKeptByTheHost(t *testing.T) {
	state := t.TempDir()
	cwd := t.TempDir()
	asked := 0
	first := &trust{path: filepath.Join(state, trustFile)}
	if err := first.check(t.Context(), cwd, "chat", askWith(t, agent.TrustYes, &asked)); err != nil || asked != 1 {
		t.Fatalf("asked %d: %v", asked, err)
	}
	again := &trust{path: filepath.Join(state, trustFile)}
	if err := again.check(t.Context(), filepath.Join(cwd), "chat", askWith(t, "", &asked)); err != nil || asked != 1 {
		t.Fatalf("asked again after a Trust: %d, %v", asked, err)
	}
}

// Not now goes ahead in a folder with nothing of Antigravity's own to load,
// and stops the turn in one whose .agents config it would run; either way
// the next turn asks again.
func TestAntigravityNotNowStopsOnlyWhereItWouldLoadConfig(t *testing.T) {
	tr := &trust{path: filepath.Join(t.TempDir(), trustFile)}
	empty := t.TempDir()
	asked := 0
	if err := tr.check(t.Context(), empty, "chat", askWith(t, agent.TrustNo, &asked)); err != nil {
		t.Fatalf("an empty folder was stopped: %v", err)
	}
	hooked := t.TempDir()
	if err := os.MkdirAll(filepath.Join(hooked, ".agents"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hooked, ".agents", "hooks.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(projectConfig(hooked), "\n"); !strings.Contains(got, "Loads .agents/hooks.json") {
		t.Fatalf("card list: %q", got)
	}
	err := tr.check(t.Context(), hooked, "chat", askWith(t, agent.TrustNo, &asked))
	if err == nil || !strings.Contains(err.Error(), "once you trust the folder") {
		t.Fatalf("a folder with hooks ran after Not now: %v", err)
	}
	// No one to ask (a chat another agent started) is a no.
	if err := tr.check(t.Context(), hooked, "chat", agent.TurnIO{}); err == nil {
		t.Fatal("a folder with hooks ran with no one asked")
	}
	if tr.check(t.Context(), empty, "chat", askWith(t, agent.TrustNo, &asked)); asked != 3 {
		t.Fatalf("Not now was kept: asked %d", asked)
	}
}
