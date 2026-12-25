package chatlive

import (
	"testing"
	"time"
)

func TestViewedFollowsWhatADeviceSays(t *testing.T) {
	m, _, _ := attentionHarness(t)
	now := time.Now()
	m.now = func() time.Time { return now }

	m.Viewing("mac", "claude:s1")
	if !m.Viewed("claude:s1") || m.Viewed("claude:s2") {
		t.Fatal("want only the chat the device named viewed")
	}
	m.Viewing("mac", "claude:s2")
	if m.Viewed("claude:s1") || !m.Viewed("claude:s2") {
		t.Fatal("the next chat did not replace the last")
	}
	m.Viewing("mac", "")
	if m.Viewed("claude:s2") {
		t.Fatal("still viewed after the device said none")
	}

	// A device that went quiet, as a sleeping one does, stops counting.
	m.Viewing("mac", "claude:s1")
	now = now.Add(viewingFor)
	if m.Viewed("claude:s1") {
		t.Fatal("still viewed after the device went quiet")
	}
}
