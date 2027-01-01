package device

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/pushseal"
)

// Store holds this device's identity and everyone it has paired with. The
// private key is a 0600 file, not a keychain item.
type Store struct {
	path string

	mu       sync.RWMutex
	identity *Identity
	peers    map[ID]Peer
	// locals is what each app on this machine says it is: let in by the local
	// token, so never a peer.
	locals  map[ID]Client
	revoked []func(Revoked)
}

type fileFormat struct {
	DeviceID   ID     `json:"device_id"`
	PublicKey  string `json:"public_key"`
	PrivateKey string `json:"private_key"`
	Peers      []Peer `json:"peers"`
	// Locals outlives a restart, so a queued message keeps its sender's prompt.
	Locals map[ID]Client `json:"locals,omitempty"`
}

// Open loads the identity file, generating one on first run.
func Open(path string) (*Store, error) {
	s := &Store{path: path, peers: map[ID]Peer{}, locals: map[ID]Client{}}
	var f fileFormat
	found, err := apphome.ReadJSON(path, &f)
	if err == nil && found {
		err = s.load(f)
	}
	if err != nil {
		// Refuse rather than silently regenerating. A new identity would
		// invalidate every pairing, which is not a recovery a user expects.
		return nil, fmt.Errorf("device: %s is unreadable: %w", path, err)
	}
	if !found {
		if err := s.initialize(); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Store) load(f fileFormat) error {
	priv, err := base64.StdEncoding.DecodeString(f.PrivateKey)
	if err != nil || len(priv) != ed25519.PrivateKeySize {
		return fmt.Errorf("bad private key")
	}
	pub, err := base64.StdEncoding.DecodeString(f.PublicKey)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return fmt.Errorf("bad public key")
	}

	s.identity = &Identity{ID: IDFor(pub), Public: pub, private: priv}
	if s.identity.ID != f.DeviceID {
		return fmt.Errorf("device id %s does not match its key", f.DeviceID)
	}
	for _, p := range f.Peers {
		s.peers[p.ID] = p
	}
	maps.Copy(s.locals, f.Locals)
	return nil
}

func (s *Store) initialize() error {
	id, err := Generate()
	if err != nil {
		return err
	}
	s.identity = id
	return s.save()
}

func (s *Store) Identity() *Identity {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.identity
}

// Peer returns a paired device.
func (s *Store) Peer(id ID) (Peer, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	p, ok := s.peers[id]
	if !ok {
		return Peer{}, ErrUnknownDevice
	}
	return p, nil
}

// Client is what a paired device, or an app on this machine, last said it is;
// false for a device that never said.
func (s *Store) Client(id ID) (Client, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if p, ok := s.peers[id]; ok {
		return p.Client, true
	}
	c, ok := s.locals[id]
	return c, ok
}

func (s *Store) Peers() []Peer {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Peer, 0, len(s.peers))
	for _, p := range s.peers {
		out = append(out, p)
	}
	return out
}

// Add records a paired device.
func (s *Store) Add(p Peer) error {
	if !ValidPhoneKey(p.Public) || IDFor(p.Public) != p.ID {
		return ErrBadKey.Errorf("%s", p.ID)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if p.AddedAt == 0 {
		p.AddedAt = time.Now().UnixMilli()
	}
	return s.commit(func() { s.peers[p.ID] = p })
}

// Revoked is a device just removed, as it was (its label and push targets,
// for its own last alert), and the device that removed it: empty for the CLI.
type Revoked struct {
	Device Peer
	By     ID
}

// OnRevoke adds fn to what runs once a device is revoked, outside the lock, so
// each transport can end the sessions that device still holds.
func (s *Store) OnRevoke(fn func(Revoked)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revoked = append(s.revoked, fn)
}

// Revoke deletes a paired device and its push targets; its next hello is
// refused as unknown. caller is the device asking, which removes itself by
// forgetting the host instead.
func (s *Store) Revoke(caller, id ID) error {
	removed, listeners, err := s.revoke(caller, id)
	for _, fn := range listeners {
		fn(Revoked{Device: removed, By: caller})
	}
	return err
}

// revoke returns the device removed and the listeners to tell once the lock
// is released.
func (s *Store) revoke(caller, id ID) (Peer, []func(Revoked), error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch id {
	case caller:
		return Peer{}, nil, ErrRevokeSelf
	case s.identity.ID:
		return Peer{}, nil, ErrRevokeHost
	}
	removed, ok := s.peers[id]
	if !ok {
		return Peer{}, nil, ErrUnknownDevice
	}
	if err := s.commit(func() { delete(s.peers, id) }); err != nil {
		return Peer{}, nil, err
	}
	return removed, slices.Clone(s.revoked), nil
}

// The RegisterPush kinds: the alert token is the empty kind.
const (
	// PushToStart is the token that starts the phone's Live Activity.
	PushToStart = "start"
	// PushActivity is the update token of the Live Activity running.
	PushActivity = "activity"
	// PushStepsStart is the token that starts a plugin's step activity.
	PushStepsStart = "steps_start"
	// PushSteps is one step activity's update token, saved by its key with
	// RegisterStepsPush.
	PushSteps = "steps"
	// PushKeyChanged is no token: the phone sent a new push key, so every
	// card it shows needs its state again, sealed under it.
	PushKeyChanged = "push_key"
)

// RegisterPush saves one of the phone's tokens by kind. An empty token
// removes it, so an ended activity needs no other call.
func (s *Store) RegisterPush(id ID, kind string, target PushTarget) error {
	if kind == PushSteps {
		return fmt.Errorf("%w: a steps token is saved by its activity's key", errkind.ErrInvalid)
	}
	if err := s.checkPush(id, kind, target); err != nil {
		return err
	}
	return s.updatePush(id, func(p *Peer) {
		field := pushField(p, kind)
		if target.Token == "" {
			*field = nil
			return
		}
		// The host stamps when it first saw a token; the phone saves the same
		// one again on every reconnect, which must not restart the clock.
		target.ForService = true
		target.At = time.Now().UnixMilli()
		if old := *field; old != nil && old.Token == target.Token {
			target.At = old.At
		}
		*field = &target
		if kind != PushActivity {
			s.release(id, kind, target)
		}
	})
}

// RegisterStepsPush saves the update token of the step activity key names;
// an empty token removes it.
func (s *Store) RegisterStepsPush(id ID, key string, target PushTarget) error {
	if key == "" || len(key) > maxActivityKey {
		return fmt.Errorf("%w: a steps token needs its activity's key, at most %d bytes", errkind.ErrInvalid, maxActivityKey)
	}
	if err := s.checkPush(id, PushSteps, target); err != nil {
		return err
	}
	return s.updatePush(id, func(p *Peer) {
		steps := maps.Clone(p.Steps)
		if target.Token == "" {
			delete(steps, key)
		} else {
			target.ForService = true
			target.At = time.Now().UnixMilli()
			if old, ok := steps[key]; ok && old.Token == target.Token {
				target.At = old.At
			}
			if steps == nil {
				steps = map[string]PushTarget{}
			}
			steps[key] = target
		}
		p.Steps = steps
	})
}

// HeldPush is one push token the host keeps for a phone, as hello reports
// it: the token's hash, so the phone can skip re-sending one the host has,
// and when its grant was signed, so it re-sends before the grant expires.
type HeldPush struct {
	Kind string `json:"kind"`
	// Activity is the step activity a "steps" token updates.
	Activity    string `json:"activity,omitempty"`
	TokenSHA256 string `json:"token_sha256"`
	Environment string `json:"environment"`
	GrantedAt   int64  `json:"granted_at"`
	// Integrity is whether an Android phone sent Play Integrity evidence with
	// the grant that is still good; one without it re-sends once it can.
	Integrity bool `json:"integrity,omitempty"`
	Quiet     bool `json:"quiet,omitempty"`
}

// HeldPush lists the tokens the host keeps for a device, steps by key.
func (s *Store) HeldPush(id ID) []HeldPush {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.peers[id]
	if !ok {
		return nil
	}
	held := func(kind, activity string, t PushTarget) HeldPush {
		sum := sha256.Sum256([]byte(t.Token))
		return HeldPush{Kind: kind, Activity: activity, TokenSHA256: hex.EncodeToString(sum[:]),
			Environment: t.Environment, GrantedAt: t.GrantedAt, Integrity: t.Integrity != "" && t.ForService, Quiet: t.Quiet}
	}
	out := []HeldPush{}
	for _, kind := range []string{"", PushToStart, PushActivity, PushStepsStart} {
		if t := *pushField(&p, kind); t != nil {
			out = append(out, held(kind, "", *t))
		}
	}
	for _, key := range slices.Sorted(maps.Keys(p.Steps)) {
		out = append(out, held(PushSteps, key, p.Steps[key]))
	}
	return out
}

// ForgetStepsPush drops a step activity's dead token, unless the phone has
// replaced it meanwhile.
func (s *Store) ForgetStepsPush(id ID, key, token string) error {
	return s.updatePush(id, func(p *Peer) {
		if old, ok := p.Steps[key]; ok && old.Token == token {
			steps := maps.Clone(p.Steps)
			delete(steps, key)
			p.Steps = steps
		}
	})
}

// checkPush validates a token and, unless it is the empty "forget it",
// the grant the phone signed for it.
func (s *Store) checkPush(id ID, kind string, target PushTarget) error {
	if err := target.validate(kind); err != nil {
		return err
	}
	if target.Token == "" {
		return nil
	}
	peer, err := s.Peer(id)
	if err != nil {
		return err
	}
	msg := PushGrantMessage(s.identity.ID, target.Token, target.Environment, target.GrantedAt)
	if _, err := VerifyPushProof(peer.Public, msg, target.Grant); err != nil {
		return ErrBadGrant
	}
	return nil
}

// Greeting is what the host holds for an app that just said what it is.
type Greeting struct {
	Push []HeldPush
	// PushSeal is the highest push_seal level sealed for it, and PushKeyID the
	// key held for it: 0 and "" for an app that gets no pushes.
	PushSeal  int
	PushKeyID string
}

// Hello saves what an app says it is as it connects, and answers what the
// host holds for it. local is a caller let in by the local token: this
// machine's own app, which is no peer and holds no push token.
func (s *Store) Hello(id ID, c Client, local bool) (Greeting, error) {
	if local {
		return Greeting{Push: []HeldPush{}}, s.SetLocalClient(id, c)
	}
	if err := s.SetClient(id, c); err != nil {
		return Greeting{}, err
	}
	g := Greeting{Push: s.HeldPush(id), PushSeal: pushseal.FeatureAlertReplies}
	if peer, err := s.Peer(id); err == nil && len(peer.PushKey) > 0 {
		g.PushKeyID = pushseal.KeyID(peer.PushKey)
	}
	return g, nil
}

// SetClient saves what a device says it is. The phone says it on every
// connect, so an unchanged client writes nothing.
func (s *Store) SetClient(id ID, c Client) error {
	if err := c.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.peers[id]
	if !ok {
		return ErrUnknownDevice
	}
	if p.Client.same(c) {
		return nil
	}
	return s.commit(func() {
		p.Client = c
		// An app that no longer opens sealed pushes, as after a downgrade,
		// loses its key and its pushes; its next upgrade sends a new key.
		if c.Features[FeaturePushSeal] == 0 {
			p.PushKey = nil
		}
		s.peers[id] = p
	})
}

// SetLocalClient saves what an app on this machine says it is. Only for a
// caller let in by the local token.
func (s *Store) SetLocalClient(id ID, c Client) error {
	if err := c.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	before, had := s.locals[id]
	if had && before.same(c) {
		return nil
	}
	s.locals[id] = c
	if err := s.save(); err != nil {
		if had {
			s.locals[id] = before
		} else {
			delete(s.locals, id)
		}
		return err
	}
	return nil
}

// SetPushKey saves the secret a phone seals its pushes with; empty forgets
// it. changed is false for the key it already held, as on a resend.
func (s *Store) SetPushKey(id ID, secret []byte) (changed bool, err error) {
	if len(secret) != 0 && len(secret) != pushseal.SecretSize {
		return false, fmt.Errorf("%w: push key must be %d bytes", errkind.ErrInvalid, pushseal.SecretSize)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.peers[id]
	if !ok {
		return false, ErrUnknownDevice
	}
	if bytes.Equal(p.PushKey, secret) {
		return false, nil
	}
	return true, s.commit(func() {
		p.PushKey = bytes.Clone(secret)
		s.peers[id] = p
	})
}

// ForgetPush drops a dead token of one kind, unless the phone has replaced
// it meanwhile.
func (s *Store) ForgetPush(id ID, kind, token string) error {
	return s.updatePush(id, func(p *Peer) {
		if field := pushField(p, kind); *field != nil && (*field).Token == token {
			*field = nil
		}
	})
}

// pushField is the peer's token of one kind.
func pushField(p *Peer, kind string) **PushTarget {
	switch kind {
	case PushToStart:
		return &p.PushToStart
	case PushActivity:
		return &p.Activity
	case PushStepsStart:
		return &p.StepsStart
	}
	return &p.Push
}

// maxInstallID bounds the one free-form string a phone stores here.
const maxInstallID = 64

// maxActivityKey bounds a step activity's key: its plugin and id.
const maxActivityKey = 256

// The services a push token belongs to: Apple's for iOS, Firebase Cloud
// Messaging for Android.
const (
	PushAPNs = "apns"
	PushFCM  = "fcm"
)

// maxFCMToken bounds an FCM registration token, which runs to a few hundred bytes.
const maxFCMToken = 1024

// maxIntegrity bounds a Play Integrity token, which runs to a few kilobytes.
const maxIntegrity = 16 << 10

func (t PushTarget) validate(kind string) error {
	switch {
	case kind != "" && kind != PushToStart && kind != PushActivity && kind != PushStepsStart && kind != PushSteps:
		return fmt.Errorf("%w: kind must be start, activity, steps_start, steps or empty", errkind.ErrInvalid)
	case len(t.InstallID) > maxInstallID:
		return fmt.Errorf("%w: install_id is too long", errkind.ErrInvalid)
	case t.Token == "":
		return nil
	}
	switch t.Service {
	case PushAPNs:
		if _, err := hex.DecodeString(t.Token); err != nil {
			return fmt.Errorf("%w: token must be hexadecimal", errkind.ErrInvalid)
		}
		if t.Environment != "sandbox" && t.Environment != "production" {
			return fmt.Errorf("%w: environment must be sandbox or production", errkind.ErrInvalid)
		}
	case PushFCM:
		// Android draws its Live Updates itself from data messages, so one
		// token serves alerts and both activities: registered under start or
		// steps_start, it opts the phone into that activity. FCM has no
		// per-activity tokens and no sandbox.
		if kind != "" && kind != PushToStart && kind != PushStepsStart {
			return fmt.Errorf("%w: an fcm token is an alert, start or steps_start token", errkind.ErrInvalid)
		}
		if t.Environment != "" {
			return fmt.Errorf("%w: an fcm token has no environment", errkind.ErrInvalid)
		}
		if !validFCMToken(t.Token) {
			return fmt.Errorf("%w: token is not an fcm registration token", errkind.ErrInvalid)
		}
	default:
		return fmt.Errorf("%w: service must be apns or fcm", errkind.ErrInvalid)
	}
	if len(t.Integrity) > maxIntegrity || (t.Integrity != "" && t.Service != PushFCM) {
		return fmt.Errorf("%w: an integrity token is an fcm token's, at most %d bytes", errkind.ErrInvalid, maxIntegrity)
	}
	if len(t.Grant) == 0 || len(t.Grant) > MaxPushProofBytes || t.GrantedAt <= 0 {
		return fmt.Errorf("%w: a token needs the phone's grant", errkind.ErrInvalid)
	}
	return nil
}

// release clears target from every other peer with its token or install, since
// a re-paired phone's old records would each get a copy of every push. Caller
// holds the write lock.
func (s *Store) release(owner ID, kind string, target PushTarget) {
	for id, p := range s.peers {
		t := pushField(&p, kind)
		if id == owner || *t == nil {
			continue
		}
		if (*t).Token == target.Token || (target.InstallID != "" && (*t).InstallID == target.InstallID) {
			*t = nil
			s.peers[id] = p
		}
	}
}

func (s *Store) updatePush(id ID, update func(*Peer)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.peers[id]
	if !ok {
		return ErrUnknownDevice
	}
	return s.commit(func() {
		update(&p)
		s.peers[id] = p
	})
}

// commit applies change and saves, restoring the peers if the save fails so
// memory never admits what the file does not. Caller holds the write lock.
func (s *Store) commit(change func()) error {
	before := maps.Clone(s.peers)
	change()
	if err := s.save(); err != nil {
		s.peers = before
		return err
	}
	return nil
}

// Verify authenticates a connecting device against the paired set.
func (s *Store) Verify(id ID, msg, sig []byte) error {
	p, err := s.Peer(id)
	if err != nil {
		return err
	}
	return p.Verify(id, msg, sig)
}

// save assumes the caller holds the write lock, or is initializing.
func (s *Store) save() error {
	f := fileFormat{
		DeviceID:   s.identity.ID,
		PublicKey:  base64.StdEncoding.EncodeToString(s.identity.Public),
		PrivateKey: base64.StdEncoding.EncodeToString(s.identity.private),
		Locals:     s.locals,
	}
	for _, p := range s.peers {
		f.Peers = append(f.Peers, p)
	}

	// 0600 from the first byte: the private key is never readable by others.
	return apphome.WriteJSON(s.path, f, 0o600)
}

// validFCMToken is the shape Firebase issues: URL-safe base64 with a colon
// between the instance and the token.
func validFCMToken(token string) bool {
	if len(token) > maxFCMToken {
		return false
	}
	for _, r := range token {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == ':') {
			return false
		}
	}
	return true
}
