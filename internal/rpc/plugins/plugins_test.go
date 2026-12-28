package plugins

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	pluginscore "github.com/repogoapp/host/internal/plugins"
	"github.com/repogoapp/host/internal/redact"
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

// A device's list leaves methods out, as it shows them only in a plugin's
// Details; `repogo plugins` still counts them.
func TestOnlyThisMachinesListHasMethods(t *testing.T) {
	sdk, err := filepath.Abs("../../../plugins-sdk")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(sdk, "node_modules", "zod")); err != nil {
		t.Skip("plugins-sdk has no node_modules; run bun install there")
	}
	if _, err := exec.LookPath("bun"); err != nil {
		t.Skip("no bun")
	}
	// A Unix socket's path is capped near 100 bytes; t.TempDir's can be longer.
	home, err := os.MkdirTemp("", "rgr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := rpc.New(log)
	Register(r, Deps{Plugins: pluginscore.New(t.Context(), pluginscore.Config{
		Runtime: filepath.Join(sdk, "src", "run.ts"), Global: filepath.Join(home, "plugins"),
		Socket: filepath.Join(home, "plugins.sock"), DataDir: filepath.Join(home, "data"), Redact: redact.New(), Log: log,
		HostID: func() string { return "0123456789abcdef0123456789abcdef" },
	})})
	local, phone := rpc.Caller{Device: "mac", Scope: rpc.ScopeLocal}, rpc.Caller{Device: "phone", Scope: rpc.ScopeRemote}
	call := func(c rpc.Caller, method, params string, out any) {
		t.Helper()
		raw, err := r.Call(t.Context(), c, method, json.RawMessage(params))
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatal(err)
		}
	}

	var made CreateResult
	agent := rpc.Caller{Device: "mac", Scope: rpc.ScopeLocal, Agent: &rpc.AgentCaller{ChatID: "claude:1", Mode: "agent"}}
	call(agent, "plugins.create", `{"name":"fly"}`, &made)
	var here, there pluginscore.Listing
	call(local, "plugins.list", `{}`, &here)
	call(phone, "plugins.list", `{}`, &there)
	if len(here.Plugins) != 1 || len(here.Plugins[0].Methods) != 1 || here.Plugins[0].Methods[0].Output != "ok, project" {
		t.Fatalf("local list = %+v", here)
	}
	if len(there.Plugins) != 1 || there.Plugins[0].Name != "fly" || there.Plugins[0].Methods != nil {
		t.Fatalf("phone's list = %+v", there)
	}
	var fly pluginscore.Detail
	call(phone, "plugins.get", `{"plugin":"fly"}`, &fly)
	if len(fly.Methods) != 1 || fly.Methods[0].Takes != "" || fly.Methods[0].Returns != "ok, project" {
		t.Fatalf("fly = %+v", fly)
	}
}
