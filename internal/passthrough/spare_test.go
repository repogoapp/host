package passthrough

import (
	"bytes"
	"crypto/tls"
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

// clientHello is a phone's first bytes to name.
func clientHello(name string) []byte {
	var hello bytes.Buffer
	// The client writes its hello, then reads EOF and gives up.
	tls.Client(&pipeConn{w: &hello}, &tls.Config{ServerName: name}).Handshake()
	return hello.Bytes()
}

func early(r *Relay) { r.EarlyHello = true }

// holdSpare opens a spare by hand and waits for the relay to hold n.
func holdSpare(t *testing.T, s *stack, n int) (net.Conn, func() []byte) {
	t.Helper()
	s.relay.mu.Lock()
	key := s.relay.links[s.host.ID].spareKey
	s.relay.mu.Unlock()
	conn, reader, err := s.listener.dial(t.Context(), hostLine{Op: "spare", DeviceID: string(s.host.ID), Token: key})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	testwait.For(t, "the spare", func() bool { return s.relay.sparesOf(s.host.ID) == n })
	// Reads the "ok", then whatever the relay sent without waiting for "ready".
	return conn, func() []byte {
		var ok relayLine
		conn.SetReadDeadline(time.Now().Add(spareReadyTimeout / 2))
		if err := readLine(reader, &ok); err != nil || !ok.OK {
			return nil
		}
		first := make([]byte, 5)
		n, _ := io.ReadFull(reader, first)
		return first[:n]
	}
}

func TestEarlyHelloCarriesPhonesThroughSpares(t *testing.T) {
	// A dial-back would time out: only a spare can carry the phone.
	s := startWith(t, options{spares: 2, relay: func(r *Relay) { early(r); r.DialTimeout = time.Millisecond }})
	for range 5 {
		testwait.For(t, "two spares", func() bool { return s.relay.sparesOf(s.host.ID) == 2 })
		fetch(t, s)
	}
	if s.tapped.saw(secret) {
		t.Fatal("the plaintext crossed the relay")
	}
}

func TestTheHelloComesBeforeReadyOnlyWhenEarly(t *testing.T) {
	for _, on := range []bool{true, false} {
		s := startWith(t, options{relay: func(r *Relay) { r.EarlyHello = on }})
		_, sent := holdSpare(t, s, 1)
		got := make(chan []byte, 1)
		go func() { got <- sent() }()
		// The spare never says "ready", so the phone still ends on a dial-back.
		fetch(t, s)
		// A TLS handshake record: type 22, then its version.
		if hello := bytes.HasPrefix(<-got, []byte{22, 3}); hello != on {
			t.Fatalf("EarlyHello %v: hello sent before ready = %v", on, hello)
		}
	}
}

func TestEarlyHelloIsReplayedWholeAfterADeadSpare(t *testing.T) {
	s := startWith(t, options{relay: early})
	// The first takes the hello and closes; the second takes it and says nothing.
	closing, sent := holdSpare(t, s, 1)
	holdSpare(t, s, 2)
	go func() { sent(); closing.Close() }()
	fetch(t, s)
}

func TestNothingFromASpareReachesThePhoneBeforeReady(t *testing.T) {
	s := startWith(t, options{relay: early})
	conn, sent := holdSpare(t, s, 1)
	go func() {
		sent()
		conn.Write([]byte("not ready\n"))
	}()
	// The bad answer is dropped, and the phone's TLS still completes elsewhere.
	fetch(t, s)
}

func TestEarlyHelloCountsTowardTheLimits(t *testing.T) {
	used := func(on bool) int64 {
		s := startWith(t, options{spares: 1, relay: func(r *Relay) {
			r.EarlyHello, r.DialTimeout = on, time.Millisecond
			r.Limits = Limits{Burst: 1 << 20, Rate: 1 << 20, DailyCap: 1 << 30}
		}})
		testwait.For(t, "a spare", func() bool { return s.relay.sparesOf(s.host.ID) == 1 })
		conn, err := net.Dial("tcp", s.direct)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		hello := clientHello(string(s.host.ID) + suffix)
		conn.Write(hello)
		// Any answer means the hello went through; the host's flight is counted too.
		if _, err := io.ReadFull(conn, make([]byte, 5)); err != nil {
			t.Fatal(err)
		}
		m := s.relay.meterOf(s.host.ID)
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.used < int64(len(hello)) {
			t.Fatalf("EarlyHello %v: used %d, less than the %d byte hello", on, m.used, len(hello))
		}
		return m.used
	}
	early, late := used(true), used(false)
	// Certificates and signatures vary by a few bytes.
	if d := early - late; d < -16 || d > 16 {
		t.Fatalf("used %d early and %d late: the hello isn't counted once", early, late)
	}
}
