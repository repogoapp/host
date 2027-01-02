package host_test

import (
	"encoding/json"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agents"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/host"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/rpc/devices"
	"github.com/repogoapp/host/internal/testhost"
)

// The desktop app on this machine is never paired: its messages carry the
// rules for what its devices.hello says it draws, and still do after a restart.
func TestTheMachinesOwnAppGetsItsPrompt(t *testing.T) {
	const cardRules = "\n# Cards\n"
	app := device.ID("desktop-test")
	var instructions func(agent.TurnRequest) string
	cfg := testhost.Config(t)
	inner := cfg.Agents
	cfg.Agents = func(deps agent.Dependencies) (*agents.Registry, error) {
		instructions = deps.Instructions
		return inner(deps)
	}
	open := func() *host.Host {
		h, err := host.New(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(h.Close)
		return h
	}
	turn := agent.TurnRequest{Device: app, Cwd: t.TempDir()}

	h := open()
	if strings.Contains(instructions(turn), cardRules) {
		t.Fatal("an app that never said what it draws was given the card rules")
	}
	params, err := json.Marshal(devices.HelloParams{Client: device.Client{
		Platform: "desktop", Kind: "app", Features: map[string]int{"markdown": 1, "cards": 1}}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Router.Call(t.Context(), rpc.Caller{Device: app, Scope: rpc.ScopeLocal}, "devices.hello", params); err != nil {
		t.Fatalf("devices.hello from this machine: %v", err)
	}
	if !strings.Contains(instructions(turn), cardRules) {
		t.Error("no card rules after devices.hello")
	}
	if peers := h.Services.Devices.Peers(); len(peers) != 0 {
		t.Errorf("the machine's own app was listed as paired: %v", peers)
	}

	h.Close()
	open()
	if !strings.Contains(instructions(turn), cardRules) {
		t.Error("the card rules were lost in a restart")
	}
}

// A chat in a worktree still on its random name is asked to name the branch, in
// the same words once it has; the project's own folder isn't.
func TestAWorktreesAgentIsAskedToNameItsBranch(t *testing.T) {
	var instructions func(agent.TurnRequest) string
	cfg := testhost.Config(t)
	inner := cfg.Agents
	cfg.Agents = func(deps agent.Dependencies) (*agents.Registry, error) {
		instructions = deps.Instructions
		return inner(deps)
	}
	h, err := host.New(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)

	project, worktree := t.TempDir(), filepath.Join(t.TempDir(), "blue-otter")
	run := func(dir string, args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	run(project, "init", "-q", "-b", "main")
	run(project, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "first")
	run(project, "worktree", "add", "-q", "-b", "blue-otter", worktree)

	asked := instructions(agent.TurnRequest{Cwd: worktree})
	if !strings.Contains(asked, "temporary branch, `blue-otter`") {
		t.Fatalf("not asked to name the branch: %q", asked)
	}
	run(worktree, "branch", "-m", "fix/login-flash")
	if got := instructions(agent.TurnRequest{Cwd: worktree}); got != asked {
		t.Error("the prompt changed with the branch, which would restart the session")
	}
	if got := instructions(agent.TurnRequest{Cwd: project}); strings.Contains(got, "temporary branch") {
		t.Error("the project's own folder was asked too")
	}
}
