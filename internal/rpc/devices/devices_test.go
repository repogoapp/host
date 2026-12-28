package devices_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/handshake"
	"github.com/repogoapp/host/internal/hostclient"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/pushseal"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/rpc/devices"
	"github.com/repogoapp/host/internal/rpc/pairing"
	"github.com/repogoapp/host/internal/testhost"
	"github.com/repogoapp/host/internal/testwait"
)

// running is the whole host, listening on loopback and attached to a local
// relay, so revoking runs through the same wiring the host ships with.
type running struct {
	*testhost.Host
	ws    string
	relay *testhost.Relay
	pin   [32]byte
}

func start(t *testing.T) *running {
	t.Helper()
	relay := testhost.StartRelay(t)
	th := testhost.New(t, relay.On)
	addr, err := th.Listen()
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	th.Start()
	testwait.For(t, "the host to link to the relay", func() bool {
		return th.Config.Host.Status().RelayConnected
	})
	return &running{Host: th, ws: fmt.Sprintf("ws://%s/ws", addr), relay: relay, pin: th.Pin(t)}
}

// local calls the router as the CLI does: from this machine, as the host.
func (h *running) local(t *testing.T, method string, params, into any) error {
	t.Helper()
	b, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	out, err := h.Router.Call(t.Context(), rpc.Caller{Device: h.Devices.Identity().ID, Scope: rpc.ScopeLocal}, method, b)
	if err != nil || into == nil {
		return err
	}
	return json.Unmarshal(out, into)
}

func (h *running) overRelay(t *testing.T, phone *device.Identity, timeout time.Duration) (*hostclient.Client, error) {
	t.Helper()
	return h.dial(t, timeout, h.relay.Through(hostclient.Config{
		Identity: phone, Role: handshake.RoleClient, Platform: "ios",
	}, h.Devices.Identity().ID, h.pin))
}

func (h *running) overLoopback(t *testing.T, phone *device.Identity) (*hostclient.Client, error) {
	t.Helper()
	return h.dial(t, 5*time.Second, hostclient.Config{
		URL: h.ws, Identity: phone, Role: handshake.RoleClient, Platform: "ios",
	})
}

func (h *running) dial(t *testing.T, timeout time.Duration, cfg hostclient.Config) (*hostclient.Client, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), timeout)
	defer cancel()
	c, err := hostclient.Dial(ctx, cfg)
	if err == nil {
		t.Cleanup(func() { _ = c.Close() })
	}
	return c, err
}

func call(t *testing.T, c *hostclient.Client, method string, params, into any) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	return c.Call(ctx, method, params, into)
}

func generate(t *testing.T) *device.Identity {
	t.Helper()
	id, err := device.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func code(err error) int {
	var rpcErr *jsonrpc.Error
	if errors.As(err, &rpcErr) {
		return rpcErr.Code
	}
	return 0
}

// One phone removes another that joined with the reusable invite: the removed
// phone loses its channel and its socket, cannot come back with the invite or
// its key, and the phone that removed it hears the list changed.
func TestRevokeRemovesAPhoneEverywhere(t *testing.T) {
	h := start(t)
	keeper, lost := generate(t), generate(t)
	if err := h.Devices.Add(device.Peer{ID: keeper.ID, Public: keeper.Public, Label: "Keeper", Client: device.Client{Platform: "ios"}}); err != nil {
		t.Fatalf("pair keeper: %v", err)
	}

	var reusable pairing.BeginResult
	if err := h.local(t, "pair.reusable", pairing.ReusableParams{Hours: 24}, &reusable); err != nil {
		t.Fatalf("reusable invite: %v", err)
	}
	invite, err := device.DecodeInvite(reusable.QR)
	if err != nil {
		t.Fatalf("decode invite: %v", err)
	}
	join := pairing.CompleteParams{
		DeviceID: string(lost.ID), PublicKey: lost.Public, Label: "Lost", Platform: "ios",
		Proof: device.Proof(invite.Code, lost.Public),
	}
	if err := h.local(t, "pair.complete", join, nil); err != nil {
		t.Fatalf("lost phone joins with the invite: %v", err)
	}

	k, err := h.overRelay(t, keeper, 5*time.Second)
	if err != nil {
		t.Fatalf("keeper over the relay: %v", err)
	}
	lostRelay, err := h.overRelay(t, lost, 5*time.Second)
	if err != nil {
		t.Fatalf("lost phone over the relay: %v", err)
	}
	lostLocal, err := h.overLoopback(t, lost)
	if err != nil {
		t.Fatalf("lost phone over loopback: %v", err)
	}
	granted := lost.GrantPush(h.Devices.Identity().ID, device.PushTarget{Service: device.PushAPNs, Token: "abcd", Environment: "sandbox"})
	push := devices.RegisterPushParams{
		Token: granted.Token, Service: granted.Service, Environment: granted.Environment, Grant: granted.Grant, GrantedAt: granted.GrantedAt,
	}
	if err := call(t, lostRelay, "devices.register_push", push, nil); err != nil {
		t.Fatalf("lost phone registers push: %v", err)
	}

	var before devices.ListResult
	if err := call(t, k, "devices.list", nil, &before); err != nil {
		t.Fatalf("devices.list: %v", err)
	}
	if len(before.Devices) != 2 || !slices.ContainsFunc(before.Devices, func(d devices.Device) bool {
		return d.ID == lost.ID && d.Connected && !d.You
	}) {
		t.Fatalf("before revoking, list = %+v, want the lost phone connected", before.Devices)
	}

	if err := call(t, k, "devices.revoke", devices.RevokeParams{ID: lost.ID}, nil); err != nil {
		t.Fatalf("devices.revoke: %v", err)
	}

	// (b) Both open connections fail their next call.
	if err := call(t, lostRelay, "devices.list", nil, nil); err == nil {
		t.Error("the lost phone's socket through the relay still answered")
	}
	if err := call(t, lostLocal, "devices.list", nil, nil); err == nil {
		t.Error("the lost phone's loopback socket still answered")
	}

	// (a) Its hello is refused as not paired, on loopback and through the relay.
	_, err = h.overLoopback(t, lost)
	if coded := (*jsonrpc.Error)(nil); !errors.As(err, &coded) || coded.Code != jsonrpc.CodeNotPaired {
		t.Errorf("loopback hello after revoke: %v, want refused as not paired", err)
	}
	if _, err := h.overRelay(t, lost, 500*time.Millisecond); err == nil {
		t.Error("the lost phone connected through the relay after revoke")
	}

	// (c) The invite it held is over.
	if err := h.local(t, "pair.complete", join, nil); !errors.Is(err, device.ErrNoPairing) {
		t.Errorf("pair.complete with the held invite: %v, want no pairing", err)
	}

	// (d) The list is the keeper alone, in the screen's fields and nothing else.
	var raw json.RawMessage
	if err := call(t, k, "devices.list", nil, &raw); err != nil {
		t.Fatalf("devices.list: %v", err)
	}
	var after struct {
		Devices []map[string]json.RawMessage `json:"devices"`
	}
	if err := json.Unmarshal(raw, &after); err != nil {
		t.Fatal(err)
	}
	if len(after.Devices) != 1 || string(after.Devices[0]["id"]) != `"`+string(keeper.ID)+`"` {
		t.Fatalf("after revoking, list = %s, want the keeper alone", raw)
	}
	var keys []string
	for k := range after.Devices[0] {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if want := []string{"added_at", "connected", "id", "label", "platform", "you"}; !slices.Equal(keys, want) {
		t.Errorf("a listed device carries %v, want only %v", keys, want)
	}
	if strings.Contains(string(raw), "abcd") || strings.Contains(string(raw), "token") {
		t.Errorf("devices.list leaks push tokens: %s", raw)
	}

	// (e) The keeper hears it.
	timeout := time.After(testwait.Timeout)
	for heard := false; !heard; {
		select {
		case n, ok := <-k.Notifications:
			if !ok {
				t.Fatal("the keeper's connection closed before devices.changed")
			}
			heard = n.Method == "devices.changed"
		case <-timeout:
			t.Fatal("the keeper never heard devices.changed")
		}
	}
}

// (f) A phone removes itself by forgetting the host, and nobody removes the host.
func TestRevokeRefusesSelfAndHost(t *testing.T) {
	h := start(t)
	phone := generate(t)
	if err := h.Devices.Add(device.Peer{ID: phone.ID, Public: phone.Public, Label: "Phone", Client: device.Client{Platform: "ios"}}); err != nil {
		t.Fatalf("pair: %v", err)
	}
	c, err := h.overRelay(t, phone, 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	for _, id := range []device.ID{phone.ID, h.Devices.Identity().ID, "not-an-id"} {
		if err := call(t, c, "devices.revoke", devices.RevokeParams{ID: id}, nil); code(err) != jsonrpc.CodeInvalidParams {
			t.Errorf("revoking %s from the phone: %v, want invalid", id, err)
		}
	}
	if err := h.local(t, "devices.revoke", devices.RevokeParams{ID: h.Devices.Identity().ID}, nil); !errors.Is(err, rpc.ErrInvalidParams) {
		t.Errorf("revoking the host from the machine: %v, want invalid", err)
	}
	if _, err := h.Devices.Peer(phone.ID); err != nil {
		t.Errorf("a refused revoke removed the phone: %v", err)
	}
}

// A paired phone says what it is on connect: the host keeps it on the
// phone's record, keeps the platform pairing gave it, and refuses junk.
func TestHelloUpdatesTheDeviceRecord(t *testing.T) {
	h := start(t)
	phone := generate(t)
	if err := h.Devices.Add(device.Peer{ID: phone.ID, Public: phone.Public, Label: "Phone", Client: device.Client{Platform: "ios"}}); err != nil {
		t.Fatalf("pair phone: %v", err)
	}
	c, err := h.overRelay(t, phone, 5*time.Second)
	if err != nil {
		t.Fatalf("phone over the relay: %v", err)
	}

	sent := device.Client{Platform: "ios", Kind: "app", Version: "2.1.0", Build: "412", Features: map[string]int{"markdown": 1}}
	if err := call(t, c, "devices.hello", devices.HelloParams{Client: sent}, nil); err != nil {
		t.Fatalf("devices.hello: %v", err)
	}
	peer, err := h.Devices.Peer(phone.ID)
	if err != nil {
		t.Fatal(err)
	}
	if peer.Kind != "app" || peer.Version != "2.1.0" || peer.Build != "412" || peer.Features["markdown"] != 1 {
		t.Fatalf("record after hello = %+v, want %+v", peer.Client, sent)
	}

	sent.Kind = strings.Repeat("k", 65)
	if err := call(t, c, "devices.hello", devices.HelloParams{Client: sent}, nil); err == nil {
		t.Error("an oversized kind was accepted")
	}
}

// Hello reports the tokens the host keeps for the phone by hash, so a
// reconnect re-sends only what is missing or changed; a forgotten one drops out.
func TestHelloReportsTheTokensTheHostKeeps(t *testing.T) {
	h := start(t)
	phone := generate(t)
	if err := h.Devices.Add(device.Peer{ID: phone.ID, Public: phone.Public, Label: "Phone", Client: device.Client{Platform: "ios"}}); err != nil {
		t.Fatalf("pair phone: %v", err)
	}
	c, err := h.overRelay(t, phone, 5*time.Second)
	if err != nil {
		t.Fatalf("phone over the relay: %v", err)
	}
	hello := func() devices.HelloResult {
		var out devices.HelloResult
		if err := call(t, c, "devices.hello", devices.HelloParams{Client: device.Client{Platform: "ios", Kind: "app"}}, &out); err != nil {
			t.Fatalf("devices.hello: %v", err)
		}
		return out
	}
	if got := hello(); len(got.Push) != 0 || !got.QuietPush {
		t.Fatalf("hello before any token = %+v, want no token and quiet pushes taken", got)
	}

	granted := phone.GrantPush(h.Devices.Identity().ID, device.PushTarget{Service: device.PushAPNs, Token: "abcd", Environment: "sandbox"})
	register := func(token string) {
		push := devices.RegisterPushParams{Token: token, Service: granted.Service, Environment: granted.Environment,
			Grant: granted.Grant, GrantedAt: granted.GrantedAt, Kind: device.PushToStart}
		if token == "" {
			push = devices.RegisterPushParams{Kind: device.PushToStart}
		}
		if err := call(t, c, "devices.register_push", push, nil); err != nil {
			t.Fatalf("register_push %q: %v", token, err)
		}
	}
	register(granted.Token)
	sum := sha256.Sum256([]byte("abcd"))
	want := device.HeldPush{Kind: device.PushToStart, TokenSHA256: hex.EncodeToString(sum[:]),
		Environment: "sandbox", GrantedAt: granted.GrantedAt}
	if got := hello().Push; len(got) != 1 || got[0] != want {
		t.Fatalf("hello after register = %+v, want [%+v]", got, want)
	}

	register("")
	if got := hello().Push; len(got) != 0 {
		t.Fatalf("hello after forgetting = %+v, want none", got)
	}

	// Turning notifications off or on re-sends the same alert token.
	for _, quiet := range []bool{true, false} {
		push := devices.RegisterPushParams{Token: granted.Token, Service: granted.Service, Environment: granted.Environment,
			Grant: granted.Grant, GrantedAt: granted.GrantedAt, Quiet: quiet}
		if err := call(t, c, "devices.register_push", push, nil); err != nil {
			t.Fatalf("register_push quiet=%v: %v", quiet, err)
		}
		if got := hello().Push; len(got) != 1 || got[0].Quiet != quiet {
			t.Fatalf("hello after quiet=%v = %+v", quiet, got)
		}
	}
}

// A phone that opens sealed pushes sends its key over its own channel; hello
// then names the key, never carries it, and a downgraded app's hello drops it.
func TestPushKeyRoundTrip(t *testing.T) {
	h := start(t)
	phone := generate(t)
	if err := h.Devices.Add(device.Peer{ID: phone.ID, Public: phone.Public, Label: "Phone", Client: device.Client{Platform: "ios"}}); err != nil {
		t.Fatalf("pair phone: %v", err)
	}
	c, err := h.overRelay(t, phone, 5*time.Second)
	if err != nil {
		t.Fatalf("phone over the relay: %v", err)
	}
	sealing := device.Client{Platform: "ios", Kind: "app", Features: map[string]int{device.FeaturePushSeal: 1}}
	var hello devices.HelloResult
	if err := call(t, c, "devices.hello", devices.HelloParams{Client: sealing}, &hello); err != nil {
		t.Fatalf("devices.hello: %v", err)
	}
	if hello.PushSeal != pushseal.FeatureAlertReplies || hello.PushKeyID != "" {
		t.Fatalf("hello before a key = %+v", hello)
	}
	if err := call(t, c, "devices.push_key", devices.PushKeyParams{Secret: make([]byte, 16)}, nil); err == nil {
		t.Error("a short secret was accepted")
	}
	secret := []byte(strings.Repeat("s", 32))
	var saved devices.PushKeyResult
	if err := call(t, c, "devices.push_key", devices.PushKeyParams{Secret: secret}, &saved); err != nil {
		t.Fatalf("devices.push_key: %v", err)
	}
	if err := call(t, c, "devices.hello", devices.HelloParams{Client: sealing}, &hello); err != nil {
		t.Fatalf("devices.hello: %v", err)
	}
	if saved.KeyID == "" || hello.PushKeyID != saved.KeyID {
		t.Fatalf("saved %q, hello names %q", saved.KeyID, hello.PushKeyID)
	}
	var list json.RawMessage
	if err := call(t, c, "devices.list", nil, &list); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(list), "push_key") {
		t.Fatalf("devices.list carries the key: %s", list)
	}
	hello = devices.HelloResult{}
	if err := call(t, c, "devices.hello", devices.HelloParams{Client: device.Client{Platform: "ios", Kind: "app"}}, &hello); err != nil {
		t.Fatalf("devices.hello: %v", err)
	}
	if hello.PushKeyID != "" {
		t.Fatal("a hello without the feature kept the key")
	}
}
