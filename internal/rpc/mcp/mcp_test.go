package mcp

import (
	"testing"

	"github.com/repogoapp/host/internal/rpc"
)

// A plugin's params can't lift its read or claim the user's yes; a device's
// params are its own to send.
func TestAPluginCallIsHeldToItsRuntime(t *testing.T) {
	asked := CallParams{Project: "/p", Server: "stripe", Tool: "refund", Read: false, Confirmed: true}
	for _, tc := range []struct {
		name            string
		caller          rpc.Caller
		read, confirmed bool
	}{
		{"device", rpc.Caller{Scope: rpc.ScopeRemote}, false, true},
		{"plugin read", rpc.Caller{Plugin: "shop", PluginRead: true}, true, false},
		{"plugin write, unconfirmed", rpc.Caller{Plugin: "shop"}, false, false},
		{"plugin write, confirmed", rpc.Caller{Plugin: "shop", PluginConfirmed: true}, false, true},
	} {
		got := heldTo(tc.caller, asked)
		if got.Read != tc.read || got.Confirmed != tc.confirmed {
			t.Errorf("%s: read %t confirmed %t, want %t %t", tc.name, got.Read, got.Confirmed, tc.read, tc.confirmed)
		}
	}
	if got := heldTo(rpc.Caller{Plugin: "shop"}, CallParams{Read: true}); !got.Read {
		t.Error("a plugin asking for a read lost it")
	}
}
