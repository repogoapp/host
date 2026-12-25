package host_test

import (
	"encoding/json"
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
