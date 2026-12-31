// Package handshake is the three messages that open a connection: a challenge
// notification, a hello request carrying the proof, and the accepted result.
package handshake

const (
	MethodChallenge = "hello.challenge"
	MethodHello     = "hello"

	// MethodRejected refuses a handshake that failed before its hello arrived,
	// so the client can tell a refusal from a dropped connection.
	MethodRejected = "hello.rejected"
)

type Challenge struct {
	// Base64 in JSON: encoding/json does that for []byte, on both ends.
	Nonce    []byte `json:"nonce"`
	ServerID string `json:"server_id"`

	// Lets a client detect gross clock skew early, and is part of the signed
	// message so a challenge cannot be replayed from another session.
	WallMS uint64 `json:"wall_ms"`
}

type Hello struct {
	DeviceID  string `json:"device_id"`
	PublicKey []byte `json:"public_key"`
	Role      string `json:"role"`

	Platform string `json:"platform,omitempty"`
	Label    string `json:"label,omitempty"`

	// Device signature over device.ChallengeMessage(nonce, server_id, wall_ms): a tagged,
	// length-framed concatenation, independent of how this struct is encoded.
	// Canonical JSON does not exist and a signature must never need it.
	ChallengeSig []byte `json:"challenge_sig,omitempty"`

	// Localhost only: the token from the 0600 runtime file. Refused over TLS through the relay.
	LocalToken string `json:"local_token,omitempty"`

	// Deflate asks for wirecodec framing after the handshake; it applies only
	// when Accepted.Deflate confirms it.
	Deflate bool `json:"deflate,omitempty"`
}

// Accepted is the result of a successful hello.
type Accepted struct {
	// Echoed, so a client can confirm which identity was accepted.
	DeviceID string `json:"device_id"`

	// The running build, not the server's identity, so a stale binary is visible.
	ServerVersion string `json:"server_version"`

	// Deflate confirms the hello's: every message after this one, both ways,
	// is a binary frame in wirecodec framing. Absent, frames stay plain text.
	Deflate bool `json:"deflate,omitempty"`

	HostInfo

	// Unpaired admits a device this host doesn't hold only to pair, while a
	// code is live: a phone that thought it was paired has been removed.
	Unpaired bool `json:"unpaired,omitempty"`
}

// HostInfo is shared only with a device that has proved its identity.
type HostInfo struct {
	// Clients can show the name on connect, before host.status arrives.
	HostName    string `json:"host_name,omitempty"`
	DefaultName string `json:"default_name,omitempty"`
	// Absent on older hosts and while discovery is running.
	Capabilities []string `json:"capabilities,omitempty"`
	// Only a paired connection over TLS has security details to report.
	Security *Security `json:"security,omitempty"`
}

// Security describes this connection. SupportedAuth lists the device
// signatures the host accepts, independently of the one used for this hello.
type Security struct {
	TLS            string   `json:"tls"`
	Cipher         string   `json:"cipher"`
	KeyExchange    string   `json:"key_exchange,omitempty"`
	HostIdentity   string   `json:"host_identity"`
	DeviceIdentity string   `json:"device_identity"`
	TLSCertificate string   `json:"tls_certificate,omitempty"`
	SupportedAuth  []string `json:"supported_auth"`
}

type Rejected struct {
	Reason  string `json:"reason"`
	Message string `json:"message,omitempty"`
}

// RoleClient is the role a phone or tool sends: it calls and observes. Roles
// are descriptive, not load-bearing: routing is by exact device id and
// authority comes from the signature.
const RoleClient = "client"

const ReasonAuthFailed = "auth_failed"
