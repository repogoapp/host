package wsserver_test

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/wsserver"
)

// httpCall is one signed POST /rpc, as the Watch makes it.
type httpCall struct {
	id     *device.Identity
	host   device.ID // whom it signs for; the host itself by default
	at     time.Time
	method string
	params string
	sent   string // the body sent, when not the one signed
	path   string // /rpc by default
}

func (r *remote) post(t *testing.T, c httpCall) *jsonrpc.Message {
	t.Helper()
	resp := r.send(t, c)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var msg jsonrpc.Message
	if err := json.Unmarshal(b, &msg); err != nil {
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	return &msg
}

func (r *remote) send(t *testing.T, c httpCall) *http.Response {
	t.Helper()
	if c.path == "" {
		c.path = "/rpc"
	}
	if c.host == "" {
		c.host = r.devices.Identity().ID
	}
	if c.at.IsZero() {
		c.at = time.Now()
	}
	if c.params == "" {
		c.params = "{}"
	}
	body := `{"jsonrpc":"2.0","id":"1","method":"` + c.method + `","params":` + c.params + `}`
	signed, err := device.CallMessage(c.host, c.id.ID, c.at.UnixMilli(), []byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if c.sent != "" {
		body = c.sent
	}
	req, _ := http.NewRequest("POST", strings.TrimSuffix(strings.Replace(r.url, "wss://", "https://", 1), "/ws")+c.path, bytes.NewBufferString(body))
	req.Header.Set(wsserver.CallDeviceHeader, string(c.id.ID))
	req.Header.Set(wsserver.CallKeyHeader, base64.StdEncoding.EncodeToString(c.id.Public))
	req.Header.Set(wsserver.CallTimeHeader, strconv.FormatInt(c.at.UnixMilli(), 10))
	req.Header.Set(wsserver.CallSignatureHeader, base64.StdEncoding.EncodeToString(c.id.Sign(signed)))
	resp, err := r.client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// client trusts only the host's pinned key, on a connection per request.
func (r *remote) client() *http.Client {
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{
		InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if sha256.Sum256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo) != r.pin {
				return errors.New("pin")
			}
			return nil
		},
	}}}
}

func wantCode(t *testing.T, m *jsonrpc.Message, code int) {
	t.Helper()
	if m.Error == nil || m.Error.Code != code {
		t.Fatalf("reply = %s %+v, want error %d", m.Result, m.Error, code)
	}
}

func TestAPairedDeviceCallsOverHTTPS(t *testing.T) {
	r := newRemote(t)
	if m := r.post(t, httpCall{id: r.pair(t), method: "chats.list", params: `{"limit":5}`}); m.Error != nil {
		t.Fatal(m.Error)
	}
}

func TestACallOverHTTPSIsRefused(t *testing.T) {
	r := newRemote(t)
	phone := r.pair(t)
	stranger, _ := device.Generate()
	list := httpCall{id: phone, method: "chats.list"}
	for name, c := range map[string]struct {
		call httpCall
		code int
	}{
		"unpaired":           {httpCall{id: stranger, method: "chats.list"}, jsonrpc.CodeNotPaired},
		"no code to pair by": {httpCall{id: stranger, method: "pair.complete"}, jsonrpc.CodeNotPaired},
		"another host's":     {httpCall{id: phone, method: "chats.list", host: stranger.ID}, jsonrpc.CodeNotPaired},
		"changed body":       {httpCall{id: phone, method: "chats.list", sent: `{"jsonrpc":"2.0","id":"1","method":"devices.list"}`}, jsonrpc.CodeNotPaired},
		"old":                {httpCall{id: phone, method: "chats.list", at: time.Now().Add(-time.Hour)}, jsonrpc.CodeUnavailable},
		"early":              {httpCall{id: phone, method: "chats.list", at: time.Now().Add(time.Hour)}, jsonrpc.CodeUnavailable},
		"local only":         {httpCall{id: phone, method: "pair.begin"}, jsonrpc.CodeDenied},
	} {
		t.Run(name, func(t *testing.T) { wantCode(t, r.post(t, c.call), c.code) })
	}
	list.at = time.Now()
	if m := r.post(t, list); m.Error != nil {
		t.Fatal(m.Error)
	}
	wantCode(t, r.post(t, list), jsonrpc.CodeDenied)
	if err := r.devices.Revoke(r.devices.Identity().ID, phone.ID); err != nil {
		t.Fatal(err)
	}
	wantCode(t, r.post(t, httpCall{id: phone, method: "chats.list"}), jsonrpc.CodeNotPaired)
}

func TestADevicePairsOverHTTPS(t *testing.T) {
	r := newRemote(t)
	invite, err := r.pairer.Begin("", "")
	if err != nil {
		t.Fatal(err)
	}
	watch, _ := device.Generate()
	other, _ := device.Generate()
	params := func(id *device.Identity) string {
		b, _ := json.Marshal(map[string]any{"device_id": id.ID, "public_key": id.Public, "label": "Watch",
			"platform": "watchos", "proof": device.Proof(invite.Code, id.Public)})
		return string(b)
	}
	wantCode(t, r.post(t, httpCall{id: watch, method: "chats.list"}), jsonrpc.CodeNotPaired)
	wantCode(t, r.post(t, httpCall{id: watch, method: "pair.complete", params: params(other)}), jsonrpc.CodeDenied)
	if m := r.post(t, httpCall{id: watch, method: "pair.complete", params: params(watch)}); m.Error != nil {
		t.Fatal(m.Error)
	}
	if m := r.post(t, httpCall{id: watch, method: "chats.list"}); m.Error != nil {
		t.Fatal(m.Error)
	}
}
