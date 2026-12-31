package wsserver_test

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/handshake"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/wsserver"
)

// upgradeClient is a phone sending its hello in the upgrade request (plan
// 533): TLS first, then a signature over this session's exporter, then the
// upgrade. Hand-written, since a WebSocket library fixes its headers before
// TLS exists. It speaks only plain text frames.
type upgradeClient struct {
	conn   *tls.Conn
	reader *bufio.Reader
	status int
}

// hello shapes one upgrade hello; each field defaults to a valid phone's.
type hello struct {
	id       *device.Identity
	host     device.ID
	endpoint string // what the phone signs
	path     string // where it connects
	exporter []byte // overrides this session's
	header   func(string) []string
}

func (r *remote) upgrade(t *testing.T, h hello) *upgradeClient {
	t.Helper()
	if h.host == "" {
		h.host = r.devices.Identity().ID
	}
	if h.path == "" {
		h.path = "/ws"
	}
	if h.endpoint == "" {
		h.endpoint = h.path
	}
	addr := strings.TrimSuffix(strings.TrimPrefix(r.url, "wss://"), "/ws")
	conn, err := tls.Dial("tcp", addr, &tls.Config{
		MinVersion: tls.VersionTLS13, InsecureSkipVerify: true,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if sha256.Sum256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo) != r.pin {
				return errors.New("pin")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	cs := conn.ConnectionState()
	exporter, err := cs.ExportKeyingMaterial(device.TLSExporterLabel, nil, device.TLSExporterLen)
	if err != nil {
		t.Fatal(err)
	}
	if h.exporter != nil {
		exporter = h.exporter
	}
	msg, err := device.UpgradeHelloMessage(h.host, string(h.id.ID), h.endpoint)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(handshake.Hello{
		DeviceID: string(h.id.ID), PublicKey: h.id.Public, Role: handshake.RoleClient,
		Platform: "ios", Label: "Phone", ChallengeSig: h.id.Sign(device.BindTLS(msg, exporter)),
	})
	values := []string{base64.RawURLEncoding.EncodeToString(body)}
	if h.header != nil {
		values = h.header(values[0])
	}
	key := make([]byte, 16)
	rand.Read(key)
	var req strings.Builder
	fmt.Fprintf(&req, "GET %s HTTP/1.1\r\nHost: host\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n", h.path)
	fmt.Fprintf(&req, "Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: %s\r\n", base64.StdEncoding.EncodeToString(key))
	for _, v := range values {
		fmt.Fprintf(&req, "%s: %s\r\n", wsserver.UpgradeHelloHeader, v)
	}
	req.WriteString("\r\n")
	if _, err := io.WriteString(conn, req.String()); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &upgradeClient{conn: conn, reader: reader, status: resp.StatusCode}
}

// read takes one unmasked text frame from the host.
func (c *upgradeClient) read(t *testing.T) jsonrpc.Message {
	t.Helper()
	var head [2]byte
	if _, err := io.ReadFull(c.reader, head[:]); err != nil {
		t.Fatal(err)
	}
	n := int(head[1] & 0x7f)
	switch n {
	case 126:
		var ext [2]byte
		io.ReadFull(c.reader, ext[:])
		n = int(binary.BigEndian.Uint16(ext[:]))
	case 127:
		t.Fatal("frame too long for a test")
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(c.reader, payload); err != nil {
		t.Fatal(err)
	}
	var msg jsonrpc.Message
	if err := json.Unmarshal(payload, &msg); err != nil {
		t.Fatalf("frame %q: %v", payload, err)
	}
	return msg
}

// send writes one masked text frame, as a client must.
func (c *upgradeClient) send(t *testing.T, payload string) {
	t.Helper()
	if len(payload) > 125 {
		t.Fatal("a test frame stays short")
	}
	mask := make([]byte, 4)
	rand.Read(mask)
	frame := []byte{0x81, 0x80 | byte(len(payload))}
	frame = append(frame, mask...)
	for i := range len(payload) {
		frame = append(frame, payload[i]^mask[i%4])
	}
	if _, err := c.conn.Write(frame); err != nil {
		t.Fatal(err)
	}
}

func TestUpgradeHelloIsAnsweredFirstAndTheSocketWorks(t *testing.T) {
	r := newRemote(t)
	phone := r.pair(t)
	c := r.upgrade(t, hello{id: phone})
	if c.status != http.StatusSwitchingProtocols {
		t.Fatalf("status %d", c.status)
	}
	first := c.read(t)
	if first.Method == handshake.MethodChallenge {
		t.Fatal("a challenge came after an upgrade hello")
	}
	var accepted handshake.Accepted
	if first.Error != nil || json.Unmarshal(first.Result, &accepted) != nil || accepted.DeviceID != string(phone.ID) {
		t.Fatalf("first message %+v", first)
	}
	checkSecurity(t, accepted.Security, c.conn.ConnectionState(), "Ed25519")
	c.send(t, `{"jsonrpc":"2.0","id":"1","method":"devices.list","params":{}}`)
	if reply := c.read(t); reply.Error != nil || string(reply.ID) != `"1"` {
		t.Fatalf("devices.list: %+v", reply)
	}
}

func TestUpgradeHelloRefusalsAreAllAlike(t *testing.T) {
	r := newRemote(t)
	phone := r.pair(t)
	stranger, _ := device.Generate()
	other, _ := device.Generate()
	cases := map[string]hello{
		"unknown device":  {id: stranger},
		"another host":    {id: phone, host: other.ID},
		"another session": {id: phone, exporter: make([]byte, device.TLSExporterLen)},
		"another path":    {id: phone, endpoint: "/stream"},
	}
	var want []byte
	for name, h := range cases {
		c := r.upgrade(t, h)
		if c.status != http.StatusSwitchingProtocols {
			t.Fatalf("%s: status %d", name, c.status)
		}
		msg := c.read(t)
		if msg.Error == nil {
			t.Fatalf("%s: accepted", name)
		}
		got, _ := json.Marshal(msg)
		if want == nil {
			want = got
		}
		// One answer for every cause: nothing tells a paired id from a stranger.
		if string(got) != string(want) {
			t.Fatalf("%s answered %s, others %s", name, got, want)
		}
	}
}

func TestMalformedUpgradeHellosAreRefusedBeforeTheUpgrade(t *testing.T) {
	r := newRemote(t)
	phone := r.pair(t)
	cases := map[string]func(string) []string{
		"two hellos": func(v string) []string { return []string{v, v} },
		"not base64": func(string) []string { return []string{"%%%"} },
		"not json":   func(string) []string { return []string{base64.RawURLEncoding.EncodeToString([]byte("hi"))} },
		"unknown field": func(string) []string {
			return []string{b64(`{"device_id":"x","role":"client","challenge_sig":"AA==","admin":true}`)}
		},
		"a field twice": func(string) []string {
			return []string{b64(`{"device_id":"x","device_id":"y","role":"client","challenge_sig":"AA=="}`)}
		},
		"trailing data": func(string) []string {
			return []string{b64(`{"device_id":"x","role":"client","challenge_sig":"AA=="} {}`)}
		},
		"a local token": func(string) []string { return []string{b64(`{"device_id":"x","role":"client","local_token":"t"}`)} },
		"too long":      func(string) []string { return []string{strings.Repeat("A", 5000)} },
		"long label": func(string) []string {
			return []string{b64(`{"device_id":"x","role":"client","challenge_sig":"AA==","label":"` + strings.Repeat("a", 300) + `"}`)}
		},
	}
	for name, header := range cases {
		if c := r.upgrade(t, hello{id: phone, header: header}); c.status != http.StatusBadRequest {
			t.Fatalf("%s: status %d", name, c.status)
		}
	}
}

func TestAStrangerPairsWithAnUpgradeHelloOnlyWhileACodeIsLive(t *testing.T) {
	r := newRemote(t)
	stranger, _ := device.Generate()
	if msg := r.upgrade(t, hello{id: stranger}).read(t); msg.Error == nil {
		t.Fatal("a stranger got in without a code")
	}
	if _, err := r.pairer.Begin("wss://relay.test/ws", ""); err != nil {
		t.Fatal(err)
	}
	var accepted handshake.Accepted
	msg := r.upgrade(t, hello{id: stranger}).read(t)
	if msg.Error != nil || json.Unmarshal(msg.Result, &accepted) != nil || !accepted.Unpaired {
		t.Fatalf("stranger during pairing: %+v", msg)
	}
	if accepted.Security != nil {
		t.Fatal("unpaired hello included security details")
	}
	// /stream never admits a stranger.
	if msg := r.upgrade(t, hello{id: stranger, path: "/stream"}).read(t); msg.Error == nil {
		t.Fatal("a stranger opened a stream")
	}
}

func TestAnUpgradeHelloOpensAStream(t *testing.T) {
	r := newRemote(t)
	phone := r.pair(t)
	msg := r.upgrade(t, hello{id: phone, path: "/stream"}).read(t)
	if msg.Error != nil {
		t.Fatalf("stream hello refused: %+v", msg.Error)
	}
}

func b64(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
