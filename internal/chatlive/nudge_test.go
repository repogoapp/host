package chatlive

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/repogoapp/host/internal/agent"
)

// A nudge ends the wait for a burst to settle; without one it runs in full.
func TestNudgeCutsTheCoalesceWindowShort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		events, nudge := make(chan agent.Event), make(chan struct{}, 1)
		start := time.Now()
		if !drain(t.Context(), events, nudge) || time.Since(start) != coalesce {
			t.Errorf("without a nudge drain took %v, want %v", time.Since(start), coalesce)
		}
		nudge <- struct{}{}
		start = time.Now()
		if !drain(t.Context(), events, nudge) || time.Since(start) != 0 {
			t.Errorf("with a nudge drain took %v, want 0", time.Since(start))
		}
	})
}

// However a turn ends, the chat's watch flushes at once.
func TestTurnEndNudgesTheWatch(t *testing.T) {
	for name, event := range map[string]agent.Event{
		"finished": {Kind: agent.EventTurnFinished},
		"stopped":  {Kind: agent.EventTurnFinished, Error: "stopped"},
		"failed":   {Kind: agent.EventTurnFailed, Error: "boom"},
	} {
		t.Run(name, func(t *testing.T) {
			m, _, _, _ := streamHarness(t)
			w := &watch{chatID: "claude:ending", nudge: make(chan struct{}, 1)}
			m.mu.Lock()
			m.watches[w.chatID] = w
			m.mu.Unlock()
			st := &streamState{m: m, chatID: w.chatID, turnID: "turn-1"}
			if !st.apply(event) {
				t.Fatal("the turn did not end")
			}
			if len(w.nudge) != 1 {
				t.Error("the watch was not nudged")
			}
			m.mu.Lock()
			delete(m.watches, w.chatID)
			m.mu.Unlock()
		})
	}
}
