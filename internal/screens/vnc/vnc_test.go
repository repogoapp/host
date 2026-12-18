package vnc

import (
	"bufio"
	"context"
	"crypto/aes"
	"crypto/md5"
	"errors"
	"io"
	"math/big"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

func TestCopyRectMovesPixels(t *testing.T) {
	c := &Client{}
	c.resize(4, 2)
	copy(c.Screen[0:4], []byte{1, 2, 3, 4}) // pixel 0,0
	c.copyRect(0, 0, 3, 1, 1, 1)
	at := (1*4 + 3) * 4
	if string(c.Screen[at:at+4]) != string([]byte{1, 2, 3, 4}) {
		t.Fatalf("pixel at 3,1 = %v", c.Screen[at:at+4])
	}
}

// The server can decrypt what AppleCredentials sends: it derives the same key
// from its own private key and the client's public one.
func TestAppleCredentialsReachTheServer(t *testing.T) {
	p, _ := new(big.Int).SetString("ffffffffffffffffc90fdaa22168c234c4c6628b80dc1cd129024e088a67cc74020bbea63b139b22514a08798e3404ddef9519b3cd3a431b302b0a6df25f14374fe1356d6d51c245e485b576625e7ec6f44c42e9a63a3620ffffffffffffffff", 16)
	prime := p.FillBytes(make([]byte, 96))
	serverPrivate := big.NewInt(123456789)
	serverKey := new(big.Int).Exp(big.NewInt(2), serverPrivate, p).FillBytes(make([]byte, 96))
	credentials, clientKey, err := AppleCredentials(2, prime, serverKey, "server", "pass")
	if err != nil || len(credentials) != 128 || len(clientKey) != 96 {
		t.Fatalf("%d %d %v", len(credentials), len(clientKey), err)
	}
	shared := new(big.Int).Exp(new(big.Int).SetBytes(clientKey), serverPrivate, p)
	key := md5.Sum(shared.FillBytes(make([]byte, 96)))
	block, _ := aes.NewCipher(key[:])
	plain := make([]byte, 128)
	for i := 0; i < 128; i += 16 {
		block.Decrypt(plain[i:i+16], credentials[i:i+16])
	}
	if string(plain[:7]) != "server\x00" || string(plain[64:69]) != "pass\x00" {
		t.Fatalf("decrypted %q / %q", plain[:7], plain[64:69])
	}
}

// A server that takes the connection but never greets is ErrNotResponding,
// after one more try.
func TestASilentServerIsNotResponding(t *testing.T) {
	wait, retry := greetWait, greetRetry
	greetWait, greetRetry = 50*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { greetWait, greetRetry = wait, retry })
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var accepted atomic.Int32
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			defer conn.Close()
		}
	}()
	_, err = Dial(t.Context(), l.Addr().String(), "me", "pw")
	if !errors.Is(err, ErrNotResponding) {
		t.Fatalf("err %v", err)
	}
	if n := accepted.Load(); n != 2 {
		t.Fatalf("tried %d times, want 2", n)
	}
}

// Ending a session stops writing, so the server reads EOF, and Run drains
// what's still coming before it returns.
func TestASessionFinishesCleanly(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := l.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	conn, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c := &Client{conn: conn, r: bufio.NewReader(conn), Width: 1, Height: 1}
	peer := <-accepted
	defer peer.Close()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx, func() {}) }()
	// The first full-screen request arrives, then the session ends.
	request := make([]byte, 10)
	if _, err := io.ReadFull(peer, request); err != nil {
		t.Fatal(err)
	}
	cancel()
	// The server sees the client stop writing...
	if _, err := io.ReadAll(peer); err != nil {
		t.Fatalf("server read: %v", err)
	}
	// ...and can still send while Run drains, which returns without error.
	_, _ = peer.Write([]byte{msgBell})
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("run never returned")
	}
}

func TestSnapshotIsACopy(t *testing.T) {
	c := &Client{}
	c.resize(2, 1)
	copy(c.Screen, []byte{1, 2, 3, 255, 4, 5, 6, 255})
	pixels, w, h := c.Snapshot()
	c.Screen[0] = 9
	if w != 2 || h != 1 || pixels[0] != 1 || len(pixels) != 8 {
		t.Fatalf("snapshot %v %dx%d", pixels, w, h)
	}
}
