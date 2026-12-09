// Package pushseal seals what every push carries (alerts, Live Activities,
// Live Updates) with a secret one phone shares with this host, so the
// relay, Apple and Google pass ciphertext. docs/push-seal.md is the format; the phones'
// PushSeal implementations open what Seal makes.
package pushseal

import (
	"bytes"
	"compress/flate"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

// Version is the box version this host seals.
const Version = 1

// The levels of a phone's push_seal feature: at FeatureLiveActivities it opens
// Live Activity boxes (and, on Android, alerts); at FeatureAlerts an iPhone's
// notification service extension opens alerts too; at FeatureAlertReplies it
// also opens deflated boxes (SealDeflated), and saves the reply a turn's end
// alert carries.
const (
	FeatureLiveActivities = 1
	FeatureAlerts         = 2
	FeatureAlertReplies   = 3
)

// SecretSize is the length of the secret a phone sends.
const SecretSize = 32

const (
	tag       = "repogo-push-seal-v1"
	nonceSize = 12
	// The frame pads its body to a multiple of this, so small changes in
	// counts or text don't show in the length.
	padTo = 32
	// formatJSON is a frame holding JSON; formatDeflated one holding JSON
	// deflated (raw DEFLATE, RFC 1951), opened only by a phone at
	// FeatureAlertReplies.
	formatJSON     = 1
	formatDeflated = 2
	// maxInflated is the most a deflated frame may open to.
	maxInflated = 1 << 20
)

// The purposes a box is sealed for; with the bind, they are its associated
// data, so a box opens only where it was meant to.
const (
	AgentsState = "agents.state"
	StepsAttrs  = "steps.attrs"
	StepsState  = "steps.state"
	FCM         = "fcm"
	// Alert is an iOS alert's title, body, group and tap fields.
	Alert = "alert"
)

// Envelope is a sealed body as it travels: in an iOS content-state or
// attributes, or flattened into an FCM data map.
type Envelope struct {
	V   int    `json:"v"`
	KID string `json:"kid"`
	Box string `json:"box"`
}

var errOpen = errors.New("pushseal: box does not open")

// KeyID names secret without revealing it: the first 4 bytes of a tagged
// SHA-256, in hex.
func KeyID(secret []byte) string {
	sum := sha256.Sum256(append([]byte(tag+" kid"), secret...))
	return hex.EncodeToString(sum[:4])
}

// Seal encrypts body's JSON for host, purpose and bind under secret.
func Seal(secret []byte, host, purpose, bind string, body any) (Envelope, error) {
	plain, err := json.Marshal(body)
	if err != nil {
		return Envelope{}, err
	}
	return sealBytes(secret, host, purpose, bind, formatJSON, plain, rand.Read)
}

// SealDeflated is Seal with the JSON deflated before it is sealed (a sealed
// box doesn't compress), for a phone at FeatureAlertReplies: about half the
// size for a chat's rows.
func SealDeflated(secret []byte, host, purpose, bind string, body any) (Envelope, error) {
	plain, err := json.Marshal(body)
	if err != nil {
		return Envelope{}, err
	}
	deflated, err := deflate(plain)
	if err != nil {
		return Envelope{}, err
	}
	return sealBytes(secret, host, purpose, bind, formatDeflated, deflated, rand.Read)
}

func sealBytes(secret []byte, host, purpose, bind string, format byte, plain []byte, random func([]byte) (int, error)) (Envelope, error) {
	aead, err := newAEAD(secret)
	if err != nil {
		return Envelope{}, err
	}
	if len(plain) > 0xffff {
		return Envelope{}, fmt.Errorf("pushseal: body is %d bytes", len(plain))
	}
	nonce := make([]byte, nonceSize, nonceSize+len(plain)+padTo+aead.Overhead())
	if _, err := random(nonce); err != nil {
		return Envelope{}, err
	}
	box := aead.Seal(nonce, nonce, frame(format, plain), associated(host, purpose, bind))
	return Envelope{V: Version, KID: KeyID(secret), Box: base64.RawURLEncoding.EncodeToString(box)}, nil
}

// Open is Seal's inverse, for tests and the vectors: phones open their own.
func Open(secret []byte, host, purpose, bind string, e Envelope) ([]byte, error) {
	if e.V != Version || e.KID != KeyID(secret) {
		return nil, errOpen
	}
	aead, err := newAEAD(secret)
	if err != nil {
		return nil, err
	}
	box, err := base64.RawURLEncoding.DecodeString(e.Box)
	if err != nil || len(box) < nonceSize+aead.Overhead() {
		return nil, errOpen
	}
	framed, err := aead.Open(nil, box[:nonceSize], box[nonceSize:], associated(host, purpose, bind))
	if err != nil || len(framed) < 3 || (framed[0] != formatJSON && framed[0] != formatDeflated) {
		return nil, errOpen
	}
	n := int(binary.BigEndian.Uint16(framed[1:3]))
	if 3+n > len(framed) {
		return nil, errOpen
	}
	body := framed[3 : 3+n]
	if framed[0] == formatDeflated {
		return inflate(body)
	}
	return body, nil
}

// newAEAD is AES-256-GCM under the key HKDF derives from secret.
func newAEAD(secret []byte) (cipher.AEAD, error) {
	if len(secret) != SecretSize {
		return nil, fmt.Errorf("pushseal: secret must be %d bytes", SecretSize)
	}
	key, err := hkdf.Key(sha256.New, secret, nil, tag+" enc", 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// CollapseID is the APNs collapse id for id: a keyed hash, since Apple reads
// the header, so a later alert still replaces an earlier one without naming
// the chat it belongs to.
func CollapseID(secret []byte, id string) string {
	if id == "" {
		return ""
	}
	key, err := hkdf.Key(sha256.New, secret, nil, tag+" collapse", 32)
	if err != nil {
		return ""
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id))
	return hex.EncodeToString(mac.Sum(nil)[:16])
}

// deflate is plain as a formatDeflated frame holds it.
func deflate(plain []byte) ([]byte, error) {
	var out bytes.Buffer
	w, err := flate.NewWriter(&out, flate.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := w.Write(plain); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// inflate undoes deflate, refusing a body that opens past maxInflated.
func inflate(body []byte) ([]byte, error) {
	plain, err := io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(body)), maxInflated+1))
	if err != nil || len(plain) > maxInflated {
		return nil, errOpen
	}
	return plain, nil
}

// frame is the plaintext: format, body length, body, zeros to a multiple of padTo.
func frame(format byte, body []byte) []byte {
	n := 3 + len(body)
	padded := (n + padTo - 1) / padTo * padTo
	out := make([]byte, 3, padded)
	out[0] = format
	binary.BigEndian.PutUint16(out[1:], uint16(len(body)))
	out = append(out, body...)
	return append(out, make([]byte, padded-n)...)
}

// associated is the tag, then host, purpose and bind, each length-framed as
// device.PushGrantMessage frames its fields.
func associated(host, purpose, bind string) []byte {
	out := []byte(tag)
	for _, field := range []string{host, purpose, bind} {
		out = binary.BigEndian.AppendUint16(out, uint16(len(field)))
		out = append(out, field...)
	}
	return out
}
