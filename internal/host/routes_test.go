package host_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/handshake"
	"github.com/repogoapp/host/internal/host"
	"github.com/repogoapp/host/internal/hostclient"
	"github.com/repogoapp/host/internal/hostinfo"
	"github.com/repogoapp/host/internal/hostoptions"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/rpc/pairing"
	"github.com/repogoapp/host/internal/testhost"
	"github.com/repogoapp/host/internal/testwait"
)

func set(t *testing.T, th *testhost.Host, key string, on bool) {
	t.Helper()
	if _, err := th.Services.Options.Set(key, json.RawMessage(strconv.FormatBool(on)), hostoptions.Setter{Local: true}); err != nil {
		t.Fatalf("%s %t: %v", key, on, err)
	}
}

// Turning the relay off while the host runs ends its link and the phones on
// it; turning it on again brings it back, with no restart.
func TestTheRelayFollowsItsOption(t *testing.T) {
	relay := testhost.StartRelay(t)
	th := testhost.New(t, relay.On, func(c *host.Config) { c.Tailnet = true })
	if _, err := th.Listen(); err != nil {
		t.Fatal(err)
	}
	th.Start()
	linked := func() bool { return th.Config.Host.Status().RelayConnected }
	testwait.For(t, "the host to link to the relay", linked)

	phone, err := device.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if err := th.Devices.Add(device.Peer{ID: phone.ID, Public: phone.Public, Label: "Phone", Client: device.Client{Platform: "ios"}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	dial := func() (*hostclient.Client, error) {
		return hostclient.Dial(ctx, relay.Through(hostclient.Config{
			Identity: phone, Role: handshake.RoleClient, Platform: "ios",
		}, th.Devices.Identity().ID, th.Pin(t)))
	}
	c, err := dial()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// The phone may change any way in but the one it's on.
	option := func(key string, on bool) error {
		return c.Call(ctx, "host.options_set", map[string]any{"key": key, "value": on}, nil)
	}
	if option(hostoptions.KeyRelay, false) == nil {
		t.Fatal("a phone on the relay turned the relay off")
	}
	for _, on := range []bool{false, true} {
		if err := option(hostoptions.KeyTailscale, on); err != nil {
			t.Fatalf("a phone on the relay set tailscale %t: %v", on, err)
		}
	}

	set(t, th, hostoptions.KeyRelay, false)
	testwait.For(t, "the link to end", func() bool { return !linked() })
	testwait.For(t, "the phone on the relay to be dropped", func() bool { return c.Call(ctx, "host.ping", nil, nil) != nil })

	set(t, th, hostoptions.KeyRelay, true)
	testwait.For(t, "the host to link again", linked)
	again, err := dial()
	if err != nil {
		t.Fatalf("after turning the relay on again: %v", err)
	}
	again.Close()
}

// A host with no relay pairs a phone straight over the local network: the code
// carries the address, and the phone fetches the sealed invite from there.
func TestPairsOnTheLocalNetworkWithNoRelay(t *testing.T) {
	ip := hostinfo.LANIP()
	if ip == "" {
		t.Skip("no local network address on this machine")
	}
	port := freePort(t, ip)
	th := testhost.New(t, func(c *host.Config) { c.DirectPort = port })
	if _, err := th.Listen(); err != nil {
		t.Fatal(err)
	}
	th.Start()
	local := rpc.Caller{Device: "mac", Scope: rpc.ScopeLocal}
	begin := func() (pairing.BeginResult, error) {
		var begun pairing.BeginResult
		out, err := th.Router.Call(t.Context(), local, "pair.begin", json.RawMessage(`{"via":"lan"}`))
		if err == nil {
			err = json.Unmarshal(out, &begun)
		}
		return begun, err
	}
	if _, err := begin(); err == nil {
		t.Fatal("a LAN code was made with LAN off")
	}
	set(t, th, hostoptions.KeyLAN, true)
	begun, err := begin()
	if err != nil {
		t.Fatal(err)
	}
	code, address, ok := strings.Cut(begun.Code, "@")
	if want := net.JoinHostPort(ip, strconv.Itoa(port)); !ok || address != want {
		t.Fatalf("code %q, want one at %s", begun.Code, want)
	}

	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: testhost.PinnedTLS(th.Pin(t))}}
	fetch := func(lookup string) (*http.Response, error) {
		return client.Get("https://" + address + "/api/pair/" + lookup)
	}
	resp, err := fetch(device.CodeLookup(device.NewCode()))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusGone {
		t.Fatalf("another code's invite answered %s", resp.Status)
	}
	resp, err = fetch(device.CodeLookup(code))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var parked struct{ Sealed string }
	if err := json.NewDecoder(resp.Body).Decode(&parked); err != nil {
		t.Fatal(err)
	}
	invite := openInvite(t, code, parked.Sealed)
	if invite.Address != address || invite.TLSPin == nil || device.VerifyPin(invite.InviterPublic, *invite.TLSPin) != nil {
		t.Fatalf("invite %+v, want one for %s with a signed pin", invite, address)
	}

	phone, err := device.Generate()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c, err := hostclient.Dial(ctx, hostclient.Config{
		URL: "wss://" + address + "/ws", TLS: testhost.PinnedTLS(th.Pin(t)), Identity: phone, Role: handshake.RoleClient, Platform: "ios",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.Call(ctx, "pair.complete", pairing.CompleteParams{
		DeviceID: string(phone.ID), PublicKey: phone.Public, Label: "Phone", Platform: "ios", Proof: device.Proof(invite.Code, phone.Public),
	}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := th.Devices.Peer(phone.ID); err != nil {
		t.Fatalf("the phone isn't paired: %v", err)
	}
	// One code admits one phone.
	spent, err := fetch(device.CodeLookup(code))
	if err != nil {
		t.Fatal(err)
	}
	spent.Body.Close()
	if spent.StatusCode != http.StatusGone {
		t.Fatalf("a used code's invite answered %s", spent.Status)
	}
}

// openInvite is the phone's side of device.SealInvite.
func openInvite(t *testing.T, code, sealed string) device.Invite {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(sealed)
	if err != nil {
		t.Fatal(err)
	}
	key := sha256.Sum256([]byte("repogo-pair-key:" + code))
	aead, err := chacha20poly1305.New(key[:])
	if err != nil {
		t.Fatal(err)
	}
	payload, err := aead.Open(nil, make([]byte, chacha20poly1305.NonceSize), raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	invite, err := device.DecodeInvite(string(payload))
	if err != nil {
		t.Fatal(err)
	}
	return invite
}
