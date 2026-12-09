package passthrough

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/testwait"
)

func fetch(t *testing.T, s *stack) {
	t.Helper()
	resp, err := s.phone(string(s.host.ID)+suffix, s.pin)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != secret {
		t.Fatalf("body = %q", body)
	}
}

func TestPhoneTakesASpareAndTheHostOpensAnother(t *testing.T) {
	// A dial-back would time out: only a spare can carry the phone.
	s := startWith(t, options{spares: 2, relay: func(r *Relay) { r.DialTimeout = time.Millisecond }})
	testwait.For(t, "two spares", func() bool { return s.relay.sparesOf(s.host.ID) == 2 })
	for range 5 {
		fetch(t, s)
		testwait.For(t, "the spare replaced", func() bool { return s.relay.sparesOf(s.host.ID) == 2 })
	}
	if s.tapped.saw(secret) {
		t.Fatal("the plaintext crossed the relay")
	}
}

func TestNoSparesFallsBackToDialBack(t *testing.T) {
	s := start(t)
	fetch(t, s)
	if n := s.relay.sparesOf(s.host.ID); n != 0 {
		t.Fatalf("spares = %d without any asked for", n)
	}
}

func TestSilentSpareSkipsToDialBack(t *testing.T) {
	s := start(t)
	s.relay.mu.Lock()
	key := s.relay.links[s.host.ID].spareKey
	s.relay.mu.Unlock()
	// Spares that never answer the relay's "ok", as a sleeping host's.
	for range 2 {
		conn, _, err := s.listener.dial(t.Context(), hostLine{Op: "spare", DeviceID: string(s.host.ID), Token: key})
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
	}
	testwait.For(t, "the silent spares", func() bool { return s.relay.sparesOf(s.host.ID) == 2 })
	began := time.Now()
	fetch(t, s)
	// One silent spare is enough: the second is skipped for the dial-back.
	if took := time.Since(began); took < spareReadyTimeout || took > 2*spareReadyTimeout {
		t.Fatalf("took %v, want one spareReadyTimeout and a dial-back", took)
	}
}

func TestSparesHaveABudgetOfTheirOwn(t *testing.T) {
	// The host asks for three; the address's spare budget, MaxPerIP, holds two.
	s := startWith(t, options{spares: 3, relay: func(r *Relay) { r.MaxPerIP = 2 }})
	testwait.For(t, "two spares", func() bool { return s.relay.sparesOf(s.host.ID) == 2 })
	time.Sleep(200 * time.Millisecond)
	if n := s.relay.sparesOf(s.host.ID); n != 2 {
		t.Fatalf("spares = %d past the budget of 2", n)
	}
	ip, _, _ := net.SplitHostPort(s.direct)
	// Spares don't use the address's own cap: the link alone counts there.
	if n := s.relay.open(ip); n != 1 {
		t.Fatalf("open = %d, want 1 (the link)", n)
	}
	fetch(t, s)
}

func TestAHostAnsweringHalfAReadyLineCannotHoldThePhone(t *testing.T) {
	s := start(t)
	s.relay.mu.Lock()
	key := s.relay.links[s.host.ID].spareKey
	s.relay.mu.Unlock()
	conn, reader, err := s.listener.dial(t.Context(), hostLine{Op: "spare", DeviceID: string(s.host.ID), Token: key})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	// Claimed, it answers one byte of its ready line and stops.
	go func() {
		var claimed relayLine
		if readLine(reader, &claimed) == nil {
			conn.Write([]byte("{"))
		}
	}()
	testwait.For(t, "the spare", func() bool { return s.relay.sparesOf(s.host.ID) == 1 })
	began := time.Now()
	fetch(t, s)
	if took := time.Since(began); took > 2*spareReadyTimeout {
		t.Fatalf("took %v: the half-answer held the phone", took)
	}
}

func TestForgedSpareKeyIsRefused(t *testing.T) {
	s := startWith(t, options{})
	l := Listen(t.Context(), &Listener{RelayAddr: s.direct, Identity: s.host, LinkTLS: s.listener.LinkTLS, Log: s.listener.Log})
	defer l.Close()
	if l.spare(t.Context(), "not the key") {
		t.Fatal("a spare with a forged key was claimed")
	}
	if n := s.relay.sparesOf(s.host.ID); n != 0 {
		t.Fatalf("spares = %d after a forged key", n)
	}
}
