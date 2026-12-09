package wsserver

import (
	"testing"
	"time"
)

func TestFailuresAreLoggedOncePerIDAMinute(t *testing.T) {
	now := time.Unix(0, 0)
	f := failures{now: func() time.Time { return now }}
	if !f.failed("a") || f.failed("a") || !f.failed("b") {
		t.Fatal("want the first failure per id logged, the rest not")
	}
	now = now.Add(failureWindow + time.Second)
	if !f.failed("a") {
		t.Fatal("a new window logs again")
	}
	for i := range maxFailureIDs {
		f.failed(string(rune('A' + i)))
	}
	if len(f.counts) > maxFailureIDs {
		t.Fatalf("map grew to %d", len(f.counts))
	}
}
