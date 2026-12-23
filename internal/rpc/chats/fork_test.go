package chats_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/rpc/chats"
)

// A fork a phone resends after a lost reply copies the chat and sends its
// message once, and the repeat reads the turn's state as it is now.
func TestAResentForkCopiesOnce(t *testing.T) {
	k := keyedRouter(t)
	dir := filepath.Join(k.providers, "claude", "projects", "-srv-demo")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(id string) {
		line := `{"type":"user","uuid":"u1","sessionId":"` + id + `","cwd":"/srv/demo","message":{"role":"user","content":"hi"}}` + "\n"
		if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("sess-1")
	if _, err := k.r.Call(context.Background(), phone, "chats.list", json.RawMessage(`{"limit":10,"refresh":true}`)); err != nil {
		t.Fatal(err)
	}
	forks := 0
	k.rec.fork = func(agent.ForkRequest) (string, error) {
		forks++
		id := fmt.Sprintf("fork-%d", forks)
		write(id)
		return id, nil
	}
	fork := func(params string) chats.ForkResult {
		t.Helper()
		raw, err := k.r.Call(context.Background(), phone, "chats.fork", json.RawMessage(params))
		if err != nil {
			t.Fatal(err)
		}
		var out chats.ForkResult
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	const withMessage = `{"chat_id":"claude:sess-1","turn":{"prompt":"another way"},"idempotency_key":"key-1"}`
	first := fork(withMessage)
	if first.ChatID != "claude:fork-1" || first.TurnID != "turn-1" || first.State != agent.StateRunning || k.rec.last.Device != "phone" {
		t.Fatalf("first: %+v, sent %+v", first, k.rec.last)
	}
	k.turns["turn-1"] = agent.StateDone
	if again := fork(withMessage); again.ChatID != first.ChatID || again.State != agent.StateDone || forks != 1 || k.rec.runs != 1 {
		t.Fatalf("repeat: %+v, %d forks, %d turns", again, forks, k.rec.runs)
	}
	if bare := fork(`{"chat_id":"claude:sess-1","idempotency_key":"key-2"}`); bare != (chats.ForkResult{ChatID: "claude:fork-2"}) || k.rec.runs != 1 {
		t.Fatalf("without a message: %+v, %d turns", bare, k.rec.runs)
	}
}
