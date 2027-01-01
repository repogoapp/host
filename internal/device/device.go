// Package device is identity: this machine's keypair and the devices allowed
// to talk to it. There are no accounts. Stored as JSON, not in the droppable
// SQLite cache, because losing it costs every pairing.
package device

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"time"

	"github.com/repogoapp/host/internal/errkind"
)

// IDLen is how many bytes of the public key's digest form an id. The id is the
// key's fingerprint, so id and key can be checked against each other with no
// registry; 128 bits is plenty and reads in a log line.
const IDLen = 16

// ID is an opaque routing key. Never parse one for meaning: nothing about the
// platform, the pairing order, or the owner is encoded in it.
type ID string

// IDFor derives the id of a public key.
func IDFor(pub ed25519.PublicKey) ID {
	sum := sha256.Sum256(pub)
	return ID(hex.EncodeToString(sum[:IDLen]))
}

// ErrBadID is an id that is not IDLen hex-encoded bytes.
var ErrBadID = errors.New("device: id must be 16 hex-encoded bytes")

// Bytes is the raw id, as signed messages bind it.
func (id ID) Bytes() ([]byte, error) {
	b, err := hex.DecodeString(string(id))
	if err != nil || len(b) != IDLen {
		return nil, ErrBadID
	}
	return b, nil
}

// Identity is this machine's own keypair.
type Identity struct {
	ID      ID
	Public  ed25519.PublicKey
	private ed25519.PrivateKey
}

func Generate() (*Identity, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &Identity{ID: IDFor(pub), Public: pub, private: priv}, nil
}

// Sign proves possession of the private key.
func (i *Identity) Sign(msg []byte) []byte { return ed25519.Sign(i.private, msg) }

// Peer is another device this one has paired with.
type Peer struct {
	ID     ID     `json:"id"`
	Public []byte `json:"public_key"`
	Label  string `json:"label,omitempty"`
	Client
	AddedAt int64 `json:"added_at"`

	Push *PushTarget `json:"push,omitempty"`
	// PushToStart lets the host start the phone's Live Activity; Activity is
	// the update token of the one running.
	PushToStart *PushTarget `json:"push_to_start,omitempty"`
	Activity    *PushTarget `json:"activity,omitempty"`
	// StepsStart starts a plugin's step activity on the phone; Steps is each
	// running one's update token, by the activity's key. Steps is replaced,
	// never written in place, so a Peer read earlier keeps its own.
	StepsStart *PushTarget           `json:"steps_start,omitempty"`
	Steps      map[string]PushTarget `json:"steps,omitempty"`

	// PushKey is the secret the phone sent to seal its pushes
	// (pushseal); it never leaves this file.
	PushKey []byte `json:"push_key,omitempty"`
}

// FeaturePushSeal is the Client feature of a phone that opens sealed pushes,
// valued the highest box version it opens.
const FeaturePushSeal = "push_seal"

// SealKey is the secret to seal this phone's pushes with, or nil when it gets
// none: it has to have sent one and advertise push_seal at level or above.
func (p Peer) SealKey(level int) []byte {
	if len(p.PushKey) == 0 || p.Features[FeaturePushSeal] < level {
		return nil
	}
	return p.PushKey
}

// Client is what a device says it is. Pairing gives the platform; each
// connect's devices.hello refreshes all of it, since an app update changes it.
type Client struct {
	// ios, android, web or cli: a label for logs and the device list.
	Platform string `json:"platform,omitempty"`
	// app or clip.
	Kind    string `json:"kind,omitempty"`
	Version string `json:"version,omitempty"`
	Build   string `json:"build,omitempty"`
	// What the client renders, each versioned on its own; a missing name is
	// one it lacks. The host decides behavior from these, never from Version.
	Features map[string]int `json:"features,omitempty"`
}

const (
	maxClientField    = 64
	maxClientFeatures = 32
)

func (c Client) same(o Client) bool {
	return c.Platform == o.Platform && c.Kind == o.Kind && c.Version == o.Version &&
		c.Build == o.Build && maps.Equal(c.Features, o.Features)
}

func (c Client) Validate() error {
	for _, field := range []string{c.Platform, c.Kind, c.Version, c.Build} {
		if len(field) > maxClientField {
			return fmt.Errorf("%w: client fields are at most %d bytes", errkind.ErrInvalid, maxClientField)
		}
	}
	if len(c.Features) > maxClientFeatures {
		return fmt.Errorf("%w: at most %d features", errkind.ErrInvalid, maxClientFeatures)
	}
	for name := range c.Features {
		if name == "" || len(name) > maxClientField {
			return fmt.Errorf("%w: feature names are 1 to %d bytes", errkind.ErrInvalid, maxClientField)
		}
	}
	return nil
}

type PushTarget struct {
	Token string `json:"token"`
	// Service is who delivers to Token: PushAPNs or PushFCM.
	Service     string `json:"service"`
	Environment string `json:"environment"`
	// InstallID names the phone's app install, which outlives its pairings and
	// its tokens. Re-pairing leaves the old records behind, and one install
	// keeps its targets on only the newest of them.
	InstallID string `json:"install_id,omitempty"`
	// At is when the host first saved the token, in Unix milliseconds. iOS
	// ends a Live Activity after eight hours, so an older activity token is dead.
	At int64 `json:"at,omitempty"`
	// Grant carries PushProof for this host and token; GrantedAt is when the
	// phone signed it. The push service requires the accompanying platform evidence.
	Grant     []byte `json:"grant,omitempty"`
	GrantedAt int64  `json:"granted_at,omitempty"`
	// Integrity is the Play Integrity token an Android phone got for this
	// grant, which the push service decodes on its first push.
	Integrity string `json:"integrity,omitempty"`
	// ForService is whether the phone sent Integrity since pushes go to the
	// push service. Google decodes a token only once and the relay used up the
	// ones before, so the host asks for those again (HeldPush).
	ForService bool `json:"for_service,omitempty"`
	// Quiet is an alert token of a phone with notifications off: only a turn's
	// end goes to it, which wakes the app and shows nothing.
	Quiet bool `json:"quiet,omitempty"`
}

var (
	ErrUnknownDevice = errkind.New(errkind.NotFound, "device: unknown device")
	ErrRevokeSelf    = errkind.New(errkind.Invalid, "device: a device cannot revoke itself")
	ErrRevokeHost    = errkind.New(errkind.Invalid, "device: the host cannot be revoked")
	ErrBadKey        = errkind.New(errkind.Invalid, "device: public key is malformed or not the id's")
	ErrBadSignature  = errors.New("device: signature does not verify")
	ErrBadGrant      = errkind.New(errkind.Invalid, "device: push grant does not verify for this host and token")
)

// Verify checks a signature against a paired device. The id is checked against
// the key's fingerprint first, or a caller could pair someone else's id with
// their own key.
func (p Peer) Verify(claimed ID, msg, sig []byte) error {
	if !ValidPhoneKey(p.Public) {
		return ErrUnknownDevice
	}
	if IDFor(p.Public) != claimed {
		return fmt.Errorf("device: id %s does not match its public key", claimed)
	}
	if !VerifyPhone(p.Public, msg, sig) {
		return ErrBadSignature
	}
	return nil
}

// NonceLen is the challenge nonce's size. A signer refuses any other, so a
// server never chooses how much of the signed message it controls.
const NonceLen = 32

// challengeTag opens every login message. The signer writes it, so no server
// can hand out a nonce that makes these bytes read as another signature's
// message, such as a TLS pin or a rotation.
const challengeTag = "repogo-login-v1"

var ErrBadNonce = errkind.New(errkind.Invalid, "device: challenge nonce is not 32 bytes")

// ChallengeMessage binds a signature to one server and one moment: the nonce
// stops replay, the server id stops presenting it to another relay. Fields
// are length-framed, never delimited, since the server id is the peer's text.
func ChallengeMessage(nonce []byte, serverID string, wallMS uint64) ([]byte, error) {
	if len(nonce) != NonceLen || len(serverID) > math.MaxUint16 {
		return nil, ErrBadNonce
	}
	msg := make([]byte, 0, len(challengeTag)+NonceLen+2+len(serverID)+8)
	msg = append(msg, challengeTag...)
	msg = append(msg, nonce...)
	msg = binary.BigEndian.AppendUint16(msg, uint16(len(serverID)))
	msg = append(msg, serverID...)
	msg = binary.BigEndian.AppendUint64(msg, wallMS)
	return msg, nil
}

// upgradeHelloTag opens the hello a phone sends inside the WebSocket upgrade
// (plan 533). It differs from challengeTag, so neither message reads as the other.
const upgradeHelloTag = "repogo-upgrade-hello-v1"

var errFieldTooLong = errkind.New(errkind.Invalid, "device: signed field too long")

// UpgradeHelloMessage is what a phone signs, before BindTLS, to log in with
// its upgrade request: no nonce, since the TLS exporter it is bound to is
// already this connection's alone. It names the host the phone pinned, the
// phone itself and the endpoint, each length-framed.
func UpgradeHelloMessage(host ID, deviceID, endpoint string) ([]byte, error) {
	if len(host) > math.MaxUint16 || len(deviceID) > math.MaxUint16 || len(endpoint) > math.MaxUint16 {
		return nil, errFieldTooLong
	}
	msg := make([]byte, 0, len(upgradeHelloTag)+6+len(host)+len(deviceID)+len(endpoint))
	msg = append(msg, upgradeHelloTag...)
	for _, field := range []string{string(host), deviceID, endpoint} {
		msg = binary.BigEndian.AppendUint16(msg, uint16(len(field)))
		msg = append(msg, field...)
	}
	return msg, nil
}

const callTag = "repogo-call-v1"

// CallMessage is what a device signs to make one call over plain HTTPS: the
// host it is for, itself, when, and the body's hash.
func CallMessage(host, caller ID, sentMS int64, body []byte) ([]byte, error) {
	if len(host) > math.MaxUint16 || len(caller) > math.MaxUint16 {
		return nil, errFieldTooLong
	}
	msg := []byte(callTag)
	for _, field := range []ID{host, caller} {
		msg = binary.BigEndian.AppendUint16(msg, uint16(len(field)))
		msg = append(msg, field...)
	}
	msg = binary.BigEndian.AppendUint64(msg, uint64(sentMS))
	hash := sha256.Sum256(body)
	return append(msg, hash[:]...), nil
}

// PushGrantMessage is what a phone signs to let one host push to one of its
// tokens: tag first, every field length-framed, so no other signature the
// identity key makes can read as a grant.
func PushGrantMessage(host ID, token, environment string, grantedMS int64) []byte {
	msg := []byte("repogo-push-grant-v1")
	for _, field := range []string{string(host), token, environment} {
		msg = binary.BigEndian.AppendUint16(msg, uint16(len(field)))
		msg = append(msg, field...)
	}
	return binary.BigEndian.AppendUint64(msg, uint64(grantedMS))
}

// GrantPush supplies the identity signature for Go test clients; production
// push also requires Apple evidence in the proof envelope.
func (i *Identity) GrantPush(host ID, target PushTarget) PushTarget {
	if target.GrantedAt == 0 {
		target.GrantedAt = time.Now().UnixMilli()
	}
	target.Grant, _ = json.Marshal(PushProof{Signature: i.Sign(PushGrantMessage(host, target.Token, target.Environment, target.GrantedAt))})
	return target
}

// Recipients is who hears a change to what every device lists: each paired
// device, online or not (an offline one catches up on its next list), and
// each attached client that is no peer, such as the desktop app on this machine.
func Recipients(peers []Peer, attached []ID) []ID {
	ids := make([]ID, 0, len(peers)+len(attached))
	paired := make(map[ID]bool, len(peers))
	for _, peer := range peers {
		ids = append(ids, peer.ID)
		paired[peer.ID] = true
	}
	for _, id := range attached {
		if !paired[id] {
			ids = append(ids, id)
		}
	}
	return ids
}
