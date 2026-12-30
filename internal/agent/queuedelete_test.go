package agent

import (
	"errors"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/testwait"
)

func TestDeleteChatHoldsItsQueueUntilItIsGone(t *testing.T) {
	saved := &savedQueues{}
	hooks := saved.hooks()
	statuses := make(chan TurnStatus, 8)
	hooks.Status = func(st TurnStatus, _ ChatStatus, _ time.Time) { statuses <- st }
	adapter := recordingAdapter{ran: make(chan TurnRequest, 4)}
	m := NewManager(discard(), hooks, adapter)
	req := TurnRequest{ChatID: "claude:s1", Cwd: t.TempDir(), Agent: KindClaude, Prompt: "kept", SessionID: "s1"}
	m.Restore(map[string][]StoredTurn{"claude:s1": {{TurnID: "t-held", QueuedAt: time.UnixMilli(1000), Request: req}}})
	saves := len(saved.saves)

	// A delete that fails loses no message, and none starts during it.
	failed := errors.New("a fork still reads it")
	err := m.DeleteChat("claude:s1", func() error {
		if _, err := m.SendQueued("t-held", "phone"); !errors.Is(err, ErrInvalidTurn) {
			t.Errorf("Send Now during a delete = %v", err)
		}
		if _, err := m.Send(req); !errors.Is(err, ErrReserving) {
			t.Errorf("Send during a delete = %v", err)
		}
		return failed
	})
	if !errors.Is(err, failed) || len(saved.saves) != saves {
		t.Fatalf("failed delete: %v, queue saved as %+v", err, saved.last())
	}
	sent, err := m.SendQueued("t-held", "phone")
	if err != nil || adapter.next(t).Prompt != "kept" {
		t.Fatalf("Send Now after a failed delete: %v", err)
	}

	if err := m.DeleteChat("claude:s1", func() error { t.Error("removed a working chat"); return nil }); !errors.Is(err, ErrWorking) {
		t.Fatalf("delete while a turn runs = %v", err)
	}
	req.Prompt = "dropped"
	waiting, err := m.Send(req)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Stop(sent.TurnID); err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "the chat to be idle", func() bool { return m.ActiveChats() == 0 })
	for len(statuses) > 0 {
		<-statuses
	}
	if err := m.DeleteChat("claude:s1", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	if st, err := m.Status(waiting.TurnID); err != nil || st.State != StateStopped || st.Error == "" {
		t.Fatalf("dropped turn: %+v, %v", st, err)
	}
	if got := saved.last(); got.chatID != "claude:s1" || len(got.queued) != 0 {
		t.Fatalf("queue after the delete = %+v", got)
	}
	// A status would list the deleted chat again.
	if len(statuses) != 0 {
		t.Fatalf("status after the delete: %+v", <-statuses)
	}
}
