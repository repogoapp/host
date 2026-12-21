package shipping_test

import (
	"encoding/json"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/rpc"
	rpcshipping "github.com/repogoapp/host/internal/rpc/shipping"
	"github.com/repogoapp/host/internal/shipping"
)

// Screen time comes from a paired device or from an app on this machine (the
// desktop app with the local token), each under its own name; a caller with no
// device and an agent can't record it.
func TestRecordTimeTakesPairedAndLocalApps(t *testing.T) {
	ledger, err := shipping.Open(t.Context(), filepath.Join(t.TempDir(), "usage.db"), filepath.Join(t.TempDir(), "rates.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ledger.Close() })
	r := rpc.New(slog.New(slog.DiscardHandler))
	rpcshipping.Register(r, rpcshipping.Deps{
		Usage:      ledger,
		ModelLabel: func(agent.Kind, string) string { return "" },
		Checkouts:  func(string) ([]string, error) { return nil, nil },
		Device: func(c rpc.Caller) shipping.Device {
			if c.Scope == rpc.ScopeLocal {
				return shipping.Device{ID: string(c.Device), Label: "RepoGo Desktop", Platform: "desktop"}
			}
			return shipping.Device{ID: string(c.Device), Label: "iPhone", Platform: "ios"}
		},
	})

	now := time.Now()
	record := func(c rpc.Caller, id string) error {
		params, _ := json.Marshal(map[string]any{"spans": []shipping.UserSpan{{
			ID: id, Kind: shipping.ActivityUser, Cwd: "/w/app",
			StartedAtMs: now.Add(-10 * time.Minute).UnixMilli(), EndedAtMs: now.Add(-5 * time.Minute).UnixMilli(),
		}}})
		_, err := r.Call(t.Context(), c, "usage.record_time", params)
		return err
	}
	if err := record(rpc.Caller{Device: "phone", Scope: rpc.ScopeRemote}, "a"); err != nil {
		t.Fatalf("paired: %v", err)
	}
	if err := record(rpc.Caller{Device: "desktop", Scope: rpc.ScopeLocal}, "b"); err != nil {
		t.Fatalf("local app: %v", err)
	}
	if err := record(rpc.Caller{Scope: rpc.ScopeLocal}, "c"); err == nil {
		t.Fatal("a caller with no device recorded time")
	}
	if err := record(rpc.Caller{Device: "mac", Scope: rpc.ScopeLocal, Agent: &rpc.AgentCaller{}}, "d"); err == nil {
		t.Fatal("an agent recorded time")
	}

	for name, caller := range map[string]rpc.Caller{
		"plugin": {Device: "desktop", Scope: rpc.ScopeLocal, Plugin: "notes"},
		"token":  {Device: "desktop", Scope: rpc.ScopeToken, Agent: &rpc.AgentCaller{}},
	} {
		if err := record(caller, name); err == nil {
			t.Fatalf("%s recorded time", name)
		}
	}

	spans, err := ledger.Activity(t.Context(), now.Add(-time.Hour).UnixMilli(), now.UnixMilli(), shipping.Scope{}, now)
	if err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{}
	for _, s := range spans {
		labels[s.Actor] = s.Label + " " + s.Platform
	}
	if len(spans) != 2 || labels["phone"] != "iPhone ios" || labels["desktop"] != "RepoGo Desktop desktop" {
		t.Fatalf("spans = %+v", spans)
	}
}
