package plugins

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	pluginscore "github.com/repogoapp/host/internal/plugins"
	"github.com/repogoapp/host/internal/rpc"
)

// An agent's plugins.create writes the starter into the environment's
// plugins folder; in plan mode it refuses and writes nothing.
func TestCreateFromAnAgent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plugins")
	r := rpc.New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	Register(r, Deps{Plugins: pluginscore.New(t.Context(), pluginscore.Config{Global: dir, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})})
	agent := func(mode string) rpc.Caller {
		return rpc.Caller{Device: "mac", Scope: rpc.ScopeLocal, Agent: &rpc.AgentCaller{ChatID: "claude:1", Mode: mode}}
	}

	if _, err := r.Call(t.Context(), agent("plan"), "plugins.create", json.RawMessage(`{"name":"fly"}`)); err == nil || !strings.Contains(err.Error(), "plan mode") {
		t.Fatalf("plan mode: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "fly")); !os.IsNotExist(err) {
		t.Fatalf("written in plan mode: %v", err)
	}

	out, err := r.Call(t.Context(), agent("agent"), "plugins.create", json.RawMessage(`{"name":"fly","title":"Fly.io"}`))
	if err != nil {
		t.Fatal(err)
	}
	var made CreateResult
	if err := json.Unmarshal(out, &made); err != nil {
		t.Fatal(err)
	}
	if made.Dir != filepath.Join(dir, "fly") || made.Page != "~/.repogo/plugins/fly/pages/index.ui" || !made.TabMade || len(made.Files) != 3 || !strings.Contains(made.Next, "app.ts") {
		t.Fatalf("made = %+v", made)
	}
	if tab, _ := os.ReadFile(filepath.Join(dir, "plugin.ui")); !strings.Contains(string(tab), `label="Fly.io"`) {
		t.Fatalf("plugin.ui = %s", tab)
	}

	if _, err := r.Call(t.Context(), agent("agent"), "plugins.create", json.RawMessage(`{"name":"fly"}`)); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("again: %v", err)
	}
}

// `repogo plugins` lists through plugins.list as a local caller; an agent
// can't, as it isn't a tool.
func TestListFromThisMachineNotFromAgents(t *testing.T) {
	r := rpc.New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	Register(r, Deps{Plugins: pluginscore.New(t.Context(), pluginscore.Config{Global: t.TempDir(), Log: slog.New(slog.NewTextHandler(io.Discard, nil))})})
	local := rpc.Caller{Device: "mac", Scope: rpc.ScopeLocal}
	// The test host has no plugins runtime, so it answers that; what matters is it isn't refused as local.
	if _, err := r.Call(t.Context(), local, "plugins.list", json.RawMessage(`{}`)); errors.Is(err, rpc.ErrPairedOnly) {
		t.Fatalf("local: %v", err)
	}
	agent := rpc.Caller{Device: "mac", Scope: rpc.ScopeLocal, Agent: &rpc.AgentCaller{ChatID: "claude:1", Mode: "agent"}}
	if _, err := r.Call(t.Context(), agent, "plugins.list", json.RawMessage(`{}`)); err == nil {
		t.Fatal("agent: plugins.list ran")
	}
}
