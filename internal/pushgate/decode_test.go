package pushgate

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/testwait"
)

// A grant whose decode hangs at Google holds up only pushes on that grant:
// another phone's grant decodes meanwhile, and racers on one grant decode once.
func TestADecodeHoldsUpOnlyItsOwnGrant(t *testing.T) {
	slowPub, fastPub, msg := []byte("slow phone"), []byte("fast phone"), []byte("grant")
	granted := time.Now().Truncate(time.Millisecond)
	release := make(chan struct{})
	// Released on any exit too, so a failure doesn't leave Google's fake hung.
	var once sync.Once
	open := func() { once.Do(func() { close(release) }) }
	defer open()
	p, decodes := fakePlay(t, func(token string) map[string]any {
		if token == "slow" {
			<-release
			return genuine(IntegrityHash(slowPub, msg), granted)
		}
		return genuine(IntegrityHash(fastPub, msg), granted)
	})

	var slow sync.WaitGroup
	errs := make(chan error, 3)
	for range 3 {
		slow.Go(func() { errs <- p.check(t.Context(), slowPub, msg, granted, "slow", always) })
	}
	// The fast grant starts only once a slow decode is at Google, holding its grant.
	testwait.For(t, "the slow decode at Google", func() bool { return decodes.Load() > 0 })
	fast := make(chan error, 1)
	go func() { fast <- p.check(t.Context(), fastPub, msg, granted, "fast", always) }()
	select {
	case err := <-fast:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("another grant waited behind a decode still at Google")
	}

	open()
	slow.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := decodes.Load(); n != 2 {
		t.Fatalf("decoded %d times, want once per grant (2)", n)
	}
}

// A push waiting on another's decode of its grant gives up with its caller.
func TestAWaitingDecodeEndsWithItsCaller(t *testing.T) {
	pub, msg := []byte("phone"), []byte("grant")
	granted := time.Now().Truncate(time.Millisecond)
	release, first := make(chan struct{}), make(chan struct{})
	// The first decode finishes, saving its verdict, before the test's folder goes.
	defer func() { close(release); <-first }()
	p, decodes := fakePlay(t, func(string) map[string]any { <-release; return genuine(IntegrityHash(pub, msg), granted) })
	go func() {
		defer close(first)
		_ = p.check(context.Background(), pub, msg, granted, "tok", always)
	}()
	testwait.For(t, "the first decode at Google", func() bool { return decodes.Load() > 0 })
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := p.check(ctx, pub, msg, granted, "tok", always); err == nil {
		t.Fatal("a waiter outlived its caller")
	}
}

// Minted hosts on one address share its budget, every address shares the
// relay's, and windows past their minute are dropped.
func TestDecodeBudgetsAreSharedAndPruned(t *testing.T) {
	now := time.Now()
	g := New(nil, nil).WithFCM(nil, nil, nil)
	g.now = func() time.Time { return now }
	host := func(i int) device.ID { return device.ID(fmt.Sprintf("%032d", i)) }

	allowed := 0
	for i := range 2 * decodesPerMinute {
		if g.allowDecode(host(i), "203.0.113.7") {
			allowed++
		}
	}
	if allowed != decodesPerMinute {
		t.Fatalf("one address's fresh hosts got %d decodes, want %d", allowed, decodesPerMinute)
	}

	// Each new address may spend its own budget, until the relay's runs out.
	spent := decodesPerMinute
	for a := 0; spent < decodesPerRelay; a++ {
		if !g.allowDecode(host(1000+a), fmt.Sprintf("198.51.100.%d", a)) {
			t.Fatalf("decode %d refused before the relay's budget", spent+1)
		}
		spent++
	}
	if g.allowDecode(host(5000), "192.0.2.1") {
		t.Fatal("a decode past the relay's budget was allowed")
	}

	// A minute on, the lapsed windows go, and the budgets are fresh.
	now = now.Add(2 * time.Minute)
	if !g.allowDecode(host(0), "203.0.113.7") {
		t.Fatal("a fresh minute refused a decode")
	}
	g.mu.Lock()
	kept := len(g.decodes)
	g.mu.Unlock()
	if kept != 2 {
		t.Fatalf("%d decode windows kept, want just this call's host and address", kept)
	}
}
