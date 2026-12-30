package chat_test

import (
	"errors"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/testwait"
)

// deleted fails unless nothing of the chat is left, its queue included.
func (h *queueHarness) deleted(t *testing.T) {
	t.Helper()
	h.deps.Sync.Once(t.Context())
	list, err := h.deps.Cache.Chats(store.ChatQuery{})
	if err != nil || len(list.Chats) != 0 || h.files(t) != "" {
		t.Fatalf("left %+v %q, %v", list.Chats, h.files(t), err)
	}
	if queues, err := h.deps.Cache.LoadQueues(); err != nil || len(queues) != 0 {
		t.Fatalf("queues left: %+v, %v", queues, err)
	}
	for _, st := range h.mgr.List() {
		if st.State == agent.StateQueued || st.State == agent.StateRunning {
			t.Fatalf("still waiting: %+v", st)
		}
	}
}

func TestDeleteDropsHeldMessages(t *testing.T) {
	for _, restarted := range []bool{false, true} {
		h := openQueue(t)
		one := h.send(t, "one", agent.KindCodex, "")
		h.send(t, "two", agent.KindClaude, "")
		if err := h.Delete(firstChat); !errors.Is(err, agent.ErrWorking) || len(h.queued(t)) != 2 {
			t.Fatalf("delete while it works: %v, queued %+v", err, h.queued(t))
		}
		if err := h.Stop(firstChat); err != nil {
			t.Fatal(err)
		}
		testwait.For(t, "the stopped turn to end", h.settled)
		if restarted {
			h.reopenQueue(t)
		}
		if err := h.Delete(firstChat); err != nil {
			t.Fatalf("restarted %v: %v", restarted, err)
		}
		if _, err := h.mgr.SendQueued(one.TurnID, "phone"); !errors.Is(err, agent.ErrNotQueued) {
			t.Fatalf("Send Now after the delete: %v", err)
		}
		h.deleted(t)
	}
}

// A chat already switched, whose next switch failed and holds its queue.
func TestDeleteDropsMessagesBehindAFailedSwitch(t *testing.T) {
	h := openQueue(t)
	h.send(t, "hold", agent.KindClaude, "")
	close(h.codex.hold)
	testwait.For(t, "the switch", func() bool { return len(h.claude.prompts()) == 1 })
	h.codex.set(func() { h.codex.refuse = errors.New("sign in to Codex first") })
	h.send(t, "back", agent.KindCodex, "")
	close(h.claude.hold)
	testwait.For(t, "the reason", func() bool { q := h.queued(t); return len(q) == 1 && q[0].Problem != "" })
	h.deps.Sync.Once(t.Context()) // an unread last reply keeps its file
	if err := h.Delete(firstChat); err != nil {
		t.Fatal(err)
	}
	h.deleted(t)
}

// Not held, so it starts by itself once the old agent's helpers finish.
func TestDeleteRefusesWhileAMessageIsAboutToStart(t *testing.T) {
	h := openQueue(t)
	h.codex.set(func() { h.codex.helpers = true })
	later := h.send(t, "later", agent.KindClaude, "")
	close(h.codex.hold)
	testwait.For(t, "the running turn to end", h.settled)
	testwait.For(t, "a refusal that names the message", func() bool { return errors.Is(h.Delete(firstChat), agent.ErrStarting) })
	if len(h.queued(t)) != 1 || h.files(t) == "" {
		t.Fatalf("queued %+v, files %q", h.queued(t), h.files(t))
	}
	if err := h.mgr.RemoveQueued(later.TurnID); err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "the delete", func() bool { return h.Delete(firstChat) == nil })
	h.deleted(t)
}
