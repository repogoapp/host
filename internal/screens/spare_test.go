package screens

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/testwait"
)

// A stream takes the capture started ahead of it, gives it its first line,
// and the next stream starts its own.
func TestAStreamTakesTheSpare(t *testing.T) {
	c, _ := testController(Screen{ID: DisplayID, Kind: KindDisplay, Platform: PlatformMacOS})
	spare, own := filepath.Join(t.TempDir(), "spare"), filepath.Join(t.TempDir(), "own")
	c.spare.start(t.Context(), []string{"test-child", spare}, time.Minute)
	c.spare.start(t.Context(), []string{"test-child", own}, time.Minute) // one waits already

	stream := func() {
		q := newInputQueue()
		q.close()
		_ = streamChild(t.Context(), c, func([]byte) error { return nil }, nil, q, []string{"test-child", own}, []byte("first"))
	}
	stream()
	if b, _ := os.ReadFile(spare); !strings.HasPrefix(string(b), "first\n") {
		t.Fatalf("the spare took %q, want the first line", b)
	}
	if _, err := os.Stat(own); err == nil {
		t.Fatal("a second capture started beside the spare")
	}
	stream()
	if b, _ := os.ReadFile(own); !strings.HasPrefix(string(b), "first\n") {
		t.Fatalf("the next stream's own took %q", b)
	}
}

// A spare no stream comes for closes, and isn't handed out after.
func TestAnUnusedSpareCloses(t *testing.T) {
	var s spareCapture
	s.start(t.Context(), []string{"test-child", filepath.Join(t.TempDir(), "lines")}, 200*time.Millisecond)
	s.mu.Lock()
	k := s.child
	s.mu.Unlock()
	testwait.For(t, "the spare's input to close", func() bool {
		_, err := k.stdin.Write([]byte("\n"))
		return err != nil
	})
	if s.take(t.Context()) != nil {
		t.Fatal("a closed spare was handed out")
	}
}
