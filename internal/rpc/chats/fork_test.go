package chats_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/rpc/chats"
)

// A fork a phone resends after a lost reply copies the chat and sends its
// message once, and the repeat reads the turn's state as it is now. Fork is a
// key on chats.send: without it the message goes into the chat itself.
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
		id := fmt.Sprintf("copy-%d", forks)
		write(id)
		return id, nil
	}
	fork := func(params string) chats.SendResult {
		t.Helper()
		raw, err := k.r.Call(context.Background(), phone, "chats.send", json.RawMessage(params))
		if err != nil {
			t.Fatal(err)
		}
		var out chats.SendResult
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	const withMessage = `{"chat_id":"claude:sess-1","turn":{"prompt":"another way"},"fork":true,"idempotency_key":"key-1"}`
	source, err := k.db.ResolveChatID("claude:sess-1")
	if err != nil {
		t.Fatal(err)
	}
	first := fork(strings.Replace(withMessage, "claude:sess-1", string(source), 1))
	if first.ChatID != "claude:copy-1" || first.TurnID != "turn-1" || first.State != agent.StateRunning || k.rec.last.Device != "phone" ||
		k.rec.last.SessionID != "copy-1" {
		t.Fatalf("first: %+v, sent %+v", first, k.rec.last)
	}
	k.turns["turn-1"] = agent.StateDone
	if again := fork(withMessage); again.ChatID != first.ChatID || again.State != agent.StateDone || forks != 1 || k.rec.runs != 1 {
		t.Fatalf("repeat: %+v, %d forks, %d turns", again, forks, k.rec.runs)
	}
	// The same message without the key goes into the chat itself, and answers no copy.
	if plain := fork(`{"chat_id":"claude:sess-1","turn":{"prompt":"another way"},"idempotency_key":"key-2"}`); plain.ChatID != "" ||
		forks != 1 || k.rec.runs != 2 || k.rec.last.SessionID != "sess-1" {
		t.Fatalf("without fork: %+v, %d forks, sent %+v", plain, forks, k.rec.last)
	}
	// With no message the copy is made and nothing is sent. It waits with the permission that came along.
	empty := fork(`{"chat_id":"claude:sess-1","turn":{"config":{"permission_mode":"approval-required"}},"fork":true,"idempotency_key":"key-3"}`)
	if empty.ChatID != "claude:copy-2" || empty.TurnID != "" || empty.SendError != "" || k.rec.runs != 2 {
		t.Fatalf("without a message: %+v, %d turns", empty, k.rec.runs)
	}
	if info, err := k.db.Info(empty.ChatID); err != nil || info.PermissionMode != string(agent.PermissionApprovalRequired) {
		t.Fatalf("without a message it waits with %q, %v", info.PermissionMode, err)
	}
	// Only a device forks, and a fork has no running turn to steer.
	for name, call := range map[string]struct {
		caller rpc.Caller
		params string
		want   error
	}{
		"no device": {rpc.Caller{Scope: rpc.ScopeLocal}, `{"chat_id":"claude:sess-1","turn":{"prompt":"go"},"fork":true}`, errkind.ErrDenied},
		"no fork":   {phone, `{"chat_id":"claude:sess-1","turn":{"prompt":"go"},"fork_after_turn":"p1"}`, errkind.ErrInvalid},
		"cwd alone": {phone, `{"chat_id":"claude:sess-1","turn":{"prompt":"go"},"fork_cwd":"/srv/demo"}`, errkind.ErrInvalid},
		"no turn":   {phone, `{"chat_id":"claude:sess-1","fork":true,"fork_after_turn":"gone"}`, errkind.ErrInvalid},
		"steer":     {phone, `{"chat_id":"claude:sess-1","turn":{"prompt":"go"},"fork":true,"steer":true}`, errkind.ErrInvalid},
	} {
		if _, err := k.r.Call(context.Background(), call.caller, "chats.send", json.RawMessage(call.params)); !errors.Is(err, call.want) || forks != 2 {
			t.Fatalf("%s: %v, %d forks", name, err, forks)
		}
	}
}
