package device

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/errkind"
)

// Pairing has to outlive the process, or every update would mean re-pairing
// every phone.
func TestPairingSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "device.json")

	first, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := IDFor(pub)
	if err := first.Add(Peer{ID: id, Public: pub, Label: "Phone", Client: Client{Platform: "ios"}}); err != nil {
		t.Fatalf("add: %v", err)
	}
	identity := first.Identity().ID

	// A different Store over the same file: what the next `go run` sees.
	second, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}

	// The host keeping its own identity matters as much as keeping the peer:
	// a new keypair would invalidate every pairing at once.
	if second.Identity().ID != identity {
		t.Errorf("host identity changed across restart: %s -> %s", identity, second.Identity().ID)
	}

	p, err := second.Peer(id)
	if err != nil {
		t.Fatalf("paired device missing after restart: %v", err)
	}
	if p.Label != "Phone" {
		t.Errorf("label = %q, want %q", p.Label, "Phone")
	}
}

// A removed device must stay removed across a restart, or a host update would
// silently readmit every phone the user removed. Its push targets go with it.
func TestRevocationSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "device.json")

	first, err := Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	phone := addPhone(t, first, "Old phone")
	id := phone.ID
	if err := first.RegisterPush(id, "", phone.GrantPush(first.Identity().ID, PushTarget{Service: PushAPNs, Token: "ab", Environment: "sandbox"})); err != nil {
		t.Fatalf("register push: %v", err)
	}
	var told []Revoked
	first.OnRevoke(func(r Revoked) { told = append(told, r) })
	if err := first.Revoke("", id); err != nil {
		t.Fatalf("revoke: %v", err)
	}
	// As it was, push target and all, for its own last alert.
	if len(told) != 1 || told[0].Device.ID != id || told[0].Device.Label != "Old phone" || told[0].Device.Push == nil {
		t.Errorf("revoke listeners heard %+v, want %s as it was", told, id)
	}

	second, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if _, err := second.Peer(id); !errors.Is(err, ErrUnknownDevice) {
		t.Errorf("a removed device came back: %v", err)
	}
	if len(second.Peers()) != 0 {
		t.Errorf("a removed device is listed after restart")
	}
}

// Re-pairing the same phone leaves its old records active, and each carried
// the phone's token, so every push arrived once per pairing. The newest
// registration owns the token.
func TestPushTokenBelongsToOnePeer(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	phones := map[ID]*Identity{}
	add := func(label string) ID {
		p := addPhone(t, s, label)
		phones[p.ID] = p
		return p.ID
	}
	old, fresh, other := add("Old pairing"), add("New pairing"), add("Other phone")
	grant := func(id ID, target PushTarget) PushTarget { return phones[id].GrantPush(s.Identity().ID, target) }

	phone := PushTarget{Service: PushAPNs, Token: "a1b2", Environment: "production"}
	for _, id := range []ID{old, fresh} {
		if err := s.RegisterPush(id, "", grant(id, phone)); err != nil {
			t.Fatalf("register push: %v", err)
		}
		if err := s.RegisterPush(id, PushToStart, grant(id, phone)); err != nil {
			t.Fatalf("register push-to-start: %v", err)
		}
	}
	if err := s.RegisterPush(other, "", grant(other, PushTarget{Service: PushAPNs, Token: "c3d4", Environment: "sandbox"})); err != nil {
		t.Fatalf("register other: %v", err)
	}

	peer := func(id ID) Peer {
		p, err := s.Peer(id)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if p := peer(old); p.Push != nil || p.PushToStart != nil {
		t.Error("the old pairing kept the phone's token, so the phone is pushed twice")
	}
	if p := peer(fresh); p.Push == nil || p.PushToStart == nil {
		t.Error("the newest pairing lost the phone's token")
	}
	if p := peer(other); p.Push == nil || p.Push.Token != "c3d4" {
		t.Error("a different phone's token was cleared")
	}
}

// A reinstall mints a new token, so the old pairing's token no longer
// matches; the install ID still ties the two records to one phone.
func TestPushTargetBelongsToOneInstall(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	phones := map[ID]*Identity{}
	add := func(label string) ID {
		p := addPhone(t, s, label)
		phones[p.ID] = p
		return p.ID
	}
	before, after, other := add("Before reinstall"), add("After reinstall"), add("Other phone")
	grant := func(id ID, target PushTarget) PushTarget { return phones[id].GrantPush(s.Identity().ID, target) }

	regs := []struct {
		id     ID
		target PushTarget
	}{
		{before, PushTarget{Service: PushAPNs, Token: "e5f6", InstallID: "install-a", Environment: "sandbox"}},
		{other, PushTarget{Service: PushAPNs, Token: "c3d4", InstallID: "install-b", Environment: "sandbox"}},
		{after, PushTarget{Service: PushAPNs, Token: "0a0b", InstallID: "install-a", Environment: "sandbox"}},
	}
	for _, r := range regs {
		if err := s.RegisterPush(r.id, "", grant(r.id, r.target)); err != nil {
			t.Fatalf("register push: %v", err)
		}
		if err := s.RegisterPush(r.id, PushToStart, grant(r.id, r.target)); err != nil {
			t.Fatalf("register push-to-start: %v", err)
		}
	}

	if p, _ := s.Peer(before); p.Push != nil || p.PushToStart != nil {
		t.Error("the pairing from before the reinstall kept its targets")
	}
	if p, _ := s.Peer(after); p.Push == nil || p.PushToStart == nil {
		t.Error("the newest pairing lost its targets")
	}
	if p, _ := s.Peer(other); p.Push == nil || p.PushToStart == nil {
		t.Error("another install's targets were cleared")
	}
}

func addPeer(t *testing.T, s *Store, label string) ID {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := IDFor(pub)
	if err := s.Add(Peer{ID: id, Public: pub, Label: label}); err != nil {
		t.Fatalf("add %s: %v", label, err)
	}
	return id
}

// A save that fails must not leave memory admitting what the file does not:
// a device paired or revoked only in memory would change on restart.
func TestFailedSaveRollsBack(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	kept := addPeer(t, s, "Kept")
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	joiner := Peer{ID: IDFor(pub), Public: pub}

	// The atomic write creates its temp file beside the target; a read-only
	// directory makes every save fail.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })

	if err := s.Add(joiner); err == nil {
		t.Fatal("add saved into a read-only directory")
	}
	if _, err := s.Peer(joiner.ID); !errors.Is(err, ErrUnknownDevice) {
		t.Errorf("an unsaved device was admitted: %v", err)
	}
	if err := s.Revoke("", kept); err == nil {
		t.Fatal("revoke saved into a read-only directory")
	}
	if _, err := s.Peer(kept); err != nil {
		t.Errorf("an unsaved revoke took effect: %v", err)
	}
}

func TestRevokeRefusesItselfAndTheHost(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	phone := addPeer(t, s, "Phone")
	if err := s.Revoke(phone, phone); !errors.Is(err, ErrRevokeSelf) || !errors.Is(err, errkind.ErrInvalid) {
		t.Errorf("self revoke: %v", err)
	}
	if err := s.Revoke(phone, s.Identity().ID); !errors.Is(err, ErrRevokeHost) {
		t.Errorf("host revoke: %v", err)
	}
	if err := s.Revoke(phone, "missing"); !errors.Is(err, ErrUnknownDevice) {
		t.Errorf("unknown revoke: %v", err)
	}
}

func TestRegisterPushValidatesAndStamps(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	key := addPhone(t, s, "Phone")
	phone := key.ID
	bad := []struct {
		kind   string
		target PushTarget
	}{
		{"alert", PushTarget{Service: PushAPNs, Token: "ab", Environment: "sandbox"}},
		{"", PushTarget{Service: PushAPNs, Token: "not-hex", Environment: "sandbox"}},
		{"", PushTarget{Service: PushAPNs, Token: "ab", Environment: "staging"}},
		{"", PushTarget{Service: PushAPNs, Token: "ab", Environment: "sandbox", InstallID: strings.Repeat("x", 65)}},
		{"", PushTarget{Service: "gcm", Token: "ab", Environment: "sandbox"}},
		{"", PushTarget{Token: "ab", Environment: "sandbox"}},
		{PushActivity, PushTarget{Service: PushFCM, Token: "fJ3x:APA91b"}},
		{"", PushTarget{Service: PushFCM, Token: "fJ3x:APA91b", Environment: "sandbox"}},
		{"", PushTarget{Service: PushFCM, Token: "not a token"}},
		{"", PushTarget{Service: PushFCM, Token: strings.Repeat("a", maxFCMToken+1)}},
	}
	for _, b := range bad {
		if err := s.RegisterPush(phone, b.kind, b.target); !errors.Is(err, errkind.ErrInvalid) {
			t.Errorf("%q %+v: %v", b.kind, b.target, err)
		}
	}
	// A client's At is ignored; a token gets the host's clock once, and
	// saving the same token again keeps it.
	target := key.GrantPush(s.Identity().ID, PushTarget{Service: PushAPNs, Token: "ab", Environment: "sandbox", At: 1})
	if err := s.RegisterPush(phone, PushActivity, target); err != nil {
		t.Fatal(err)
	}
	p, _ := s.Peer(phone)
	if p.Activity == nil || p.Activity.At < time.Now().Add(-time.Minute).UnixMilli() {
		t.Fatalf("activity %+v", p.Activity)
	}
	first := p.Activity.At
	if err := s.updatePush(phone, func(p *Peer) {
		older := *p.Activity
		older.At = first - 1000
		p.Activity = &older
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterPush(phone, PushActivity, target); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.Peer(phone); p.Activity.At != first-1000 {
		t.Errorf("same token restarted its clock: %d, want %d", p.Activity.At, first-1000)
	}
	// A rejection of an older token leaves the newer one in place.
	if err := s.ForgetPush(phone, PushActivity, "cd"); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.Peer(phone); p.Activity == nil {
		t.Fatal("forgot a token it was not asked about")
	}
	if err := s.ForgetPush(phone, PushActivity, "ab"); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.Peer(phone); p.Activity != nil {
		t.Errorf("activity kept: %+v", p.Activity)
	}
}

func addPhone(t *testing.T, s *Store, label string) *Identity {
	t.Helper()
	phone, err := Generate()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Add(Peer{ID: phone.ID, Public: phone.Public, Label: label}); err != nil {
		t.Fatalf("add %s: %v", label, err)
	}
	return phone
}

// A token is registered only with the phone's grant for this host; one signed
// by another phone, for another host, or for another token is refused.
func TestRegisterPushNeedsThePhonesGrant(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	phone, other := addPhone(t, s, "Phone"), addPhone(t, s, "Other")
	target := PushTarget{Service: PushAPNs, Token: "a1b2", Environment: "sandbox"}
	if err := s.RegisterPush(phone.ID, "", target); !errors.Is(err, errkind.ErrInvalid) {
		t.Fatalf("no grant: %v, want invalid", err)
	}
	for name, bad := range map[string]PushTarget{
		"another phone's": other.GrantPush(s.Identity().ID, target),
		"another host's":  phone.GrantPush(other.ID, target),
		"another token's": func() PushTarget {
			g := phone.GrantPush(s.Identity().ID, PushTarget{Service: PushAPNs, Token: "ffff", Environment: "sandbox"})
			g.Token = target.Token
			return g
		}(),
	} {
		if err := s.RegisterPush(phone.ID, "", bad); !errors.Is(err, ErrBadGrant) {
			t.Errorf("%s grant: %v, want ErrBadGrant", name, err)
		}
	}
	if err := s.RegisterPush(phone.ID, "", phone.GrantPush(s.Identity().ID, target)); err != nil {
		t.Fatalf("a good grant: %v", err)
	}
}

func TestRegisterPushKeepsAnFCMToken(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	key := addPhone(t, s, "Android")
	target := key.GrantPush(s.Identity().ID, PushTarget{Service: PushFCM, Token: "fJ3x-_9:APA91bHq"})
	if err := s.RegisterPush(key.ID, "", target); err != nil {
		t.Fatal(err)
	}
	p, _ := s.Peer(key.ID)
	if p.Push == nil || p.Push.Service != PushFCM || p.Push.Token != target.Token {
		t.Fatalf("push = %+v", p.Push)
	}
	// The same token opts the phone into both Live Updates; Android has no
	// per-activity tokens.
	for _, kind := range []string{PushToStart, PushStepsStart} {
		if err := s.RegisterPush(key.ID, kind, target); err != nil {
			t.Fatalf("%s: %v", kind, err)
		}
	}
	if err := s.RegisterPush(key.ID, PushActivity, target); !errors.Is(err, errkind.ErrInvalid) {
		t.Fatalf("activity token: %v", err)
	}
	p, _ = s.Peer(key.ID)
	if p.PushToStart == nil || p.StepsStart == nil {
		t.Fatalf("opt-ins %+v %+v", p.PushToStart, p.StepsStart)
	}
	// The grant still binds the token to this phone and host.
	other := target
	other.Token = "gK4y:APA91bHq"
	if err := s.RegisterPush(key.ID, "", other); !errors.Is(err, ErrBadGrant) {
		t.Fatalf("another token's grant: %v, want ErrBadGrant", err)
	}
}

// Each step activity keeps its own token, by key; a Peer read before a
// change keeps the tokens it had.
func TestRegisterStepsPushByKey(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	key := addPhone(t, s, "Phone")
	grant := func(token string) PushTarget {
		return key.GrantPush(s.Identity().ID, PushTarget{Service: PushAPNs, Token: token, Environment: "sandbox"})
	}
	if err := s.RegisterPush(key.ID, PushSteps, grant("ab")); !errors.Is(err, errkind.ErrInvalid) {
		t.Errorf("steps without a key: %v", err)
	}
	if err := s.RegisterStepsPush(key.ID, "", grant("ab")); !errors.Is(err, errkind.ErrInvalid) {
		t.Errorf("empty key: %v", err)
	}
	if err := s.RegisterStepsPush(key.ID, "p/a", PushTarget{Service: PushAPNs, Token: "ab", Environment: "sandbox"}); !errors.Is(err, errkind.ErrInvalid) {
		t.Errorf("no grant: %v", err)
	}
	for k, token := range map[string]string{"p/a": "aa", "p/b": "bb"} {
		if err := s.RegisterStepsPush(key.ID, k, grant(token)); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := s.Peer(key.ID)
	if err := s.ForgetStepsPush(key.ID, "p/a", "ff"); err != nil {
		t.Fatal(err)
	}
	if err := s.ForgetStepsPush(key.ID, "p/a", "aa"); err != nil {
		t.Fatal(err)
	}
	if err := s.RegisterStepsPush(key.ID, "p/b", PushTarget{}); err != nil {
		t.Fatal(err)
	}
	if len(before.Steps) != 2 {
		t.Errorf("an earlier read changed: %+v", before.Steps)
	}
	if p, _ := s.Peer(key.ID); len(p.Steps) != 0 {
		t.Errorf("steps %+v", p.Steps)
	}
	if err := s.RegisterPush(key.ID, PushStepsStart, grant("cc")); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.Peer(key.ID); p.StepsStart == nil || p.StepsStart.Token != "cc" {
		t.Errorf("steps start %+v", p.StepsStart)
	}
}

// Play Integrity evidence saved before the push service was spent on the
// relay, so hello reports none and the phone sends it again.
func TestEvidenceTheRelayUsedIsAskedForAgain(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	phone := addPhone(t, s, "Phone")
	target := phone.GrantPush(s.Identity().ID, PushTarget{Service: PushFCM, Token: "a1b2", Integrity: "evidence"})
	if err := s.updatePush(phone.ID, func(p *Peer) { p.Push = &target }); err != nil {
		t.Fatal(err)
	}
	if held := s.HeldPush(phone.ID); len(held) != 1 || held[0].Integrity {
		t.Fatalf("held from before = %+v, want no evidence", held)
	}
	if err := s.RegisterPush(phone.ID, "", target); err != nil {
		t.Fatal(err)
	}
	if held := s.HeldPush(phone.ID); len(held) != 1 || !held[0].Integrity {
		t.Fatalf("held since = %+v, want evidence", held)
	}
}
