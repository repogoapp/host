package main

import (
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/notify"
	"github.com/repogoapp/host/internal/testhost"
)

type streamSink struct {
	blocked chan struct{}
	sent    int
}

func (s *streamSink) Send(_ device.ID, _ string, _ []byte) error {
	s.sent++
	if s.blocked != nil {
		s.blocked <- struct{}{}
		<-time.After(100 * time.Millisecond)
	}
	return nil
}

// Time the other chat's push while a device holds up its own for 100 ms.
// The iteration includes both pushes; healthy-us measures just the second.
func BenchmarkIndependentChatStreams(b *testing.B) {
	h := testhost.New(b)
	slow := &streamSink{blocked: make(chan struct{})}
	healthy := &streamSink{}
	h.Pushes.Attach("slow", slow)
	h.Pushes.Attach("healthy", healthy)
	h.Config.Events.Join("slow", "chat:claude:slow")
	h.Config.Events.Join("healthy", "chat:claude:healthy")
	push := func(chat string, index int) {
		h.Config.Live.Display(notify.DisplayFrame{
			Agent: agent.KindClaude, SessionID: chat, PromptID: "turn", MessageID: "message",
			Index: index, Delta: "a", At: time.Now(),
		})
	}
	var elapsed time.Duration
	index := 0
	for b.Loop() {
		done := make(chan struct{})
		go func() {
			push("slow", index)
			close(done)
		}()
		select {
		case <-slow.blocked:
		case <-time.After(time.Second):
			b.Fatal("no push to slow device")
		}
		start := time.Now()
		push("healthy", index)
		elapsed += time.Since(start)
		<-done
		index++
	}
	if healthy.sent != b.N {
		b.Fatalf("delivered %d healthy pushes, want %d", healthy.sent, b.N)
	}
	b.ReportMetric(float64(elapsed)/float64(b.N)/float64(time.Microsecond), "healthy-us")
}
