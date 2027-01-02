package chats_test

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chat"
	"github.com/repogoapp/host/internal/host"
	"github.com/repogoapp/host/internal/idempotency"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/rpc/chats"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/testhost"
)

// counting is a sender that numbers the turns it starts.
type counting struct {
	sender
	runs int
}

func (c *counting) Send(req agent.TurnRequest) (agent.TurnStatus, error) {
	c.runs++
	c.last = req
	return agent.TurnStatus{TurnID: "turn-" + string(rune('0'+c.runs)), State: agent.StateRunning}, nil
}

// turnStates is the manager's view: the turns it still holds.
type turnStates map[string]agent.TurnState

func (t turnStates) Status(id string) (agent.TurnStatus, error) {
	state, ok := t[id]
	if !ok {
		return agent.TurnStatus{}, agent.ErrNotFound
	}
	return agent.TurnStatus{TurnID: id, State: state}, nil
}

type keyed struct {
	r     *rpc.Router
	rec   *counting
	turns turnStates
	db    *store.Store
	root  string
	// providers holds each agent's own files.
	providers string
}

func keyedRouter(t *testing.T) keyed {
	t.Helper()
	var providers string
	th := testhost.New(t, func(c *host.Config) { providers = c.ProviderRoot })
	d := th.ChatDeps
	rec := &counting{}
	d.Sender = rec
	svc, err := chat.New(d)
	if err != nil {
		t.Fatal(err)
	}
	turns := turnStates{}
	r := rpc.New(slog.New(slog.DiscardHandler))
	chats.Register(r, chats.Deps{
		Chats: svc, Live: th.Config.Live,
		Keys: idempotency.New(th.Config.Store), Turns: turns, TurnChats: th.Config.Store,
		ModelLabel: modelLabel,
	})
	return keyed{r, rec, turns, th.Config.Store, th.Root, providers}
}

var phone = rpc.Caller{Device: "phone", Scope: rpc.ScopeRemote}

func (k keyed) start(t *testing.T, c rpc.Caller, prompt, key string) (chats.StartResult, error) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{
		"cwd": k.root, "agent": "codex", "turn": map[string]any{"prompt": prompt}, "idempotency_key": key,
	})
	raw, err := k.r.Call(context.Background(), c, "chats.start", b)
	var out chats.StartResult
	if err == nil {
		err = json.Unmarshal(raw, &out)
	}
	return out, err
}

// A start a phone resends after a lost reply starts one chat, and the
// repeat reads the turn's state as it is now, not as it was.
func TestAResentStartRunsOnceAndReadsTheTurnNow(t *testing.T) {
	k := keyedRouter(t)
	first, err := k.start(t, phone, "review this", "key-1")
	if err != nil || first.TurnID != "turn-1" || first.State != agent.StateRunning {
		t.Fatalf("first: %+v %v", first, err)
	}
	k.turns["turn-1"] = agent.StateDone
	again, err := k.start(t, phone, "review this", "key-1")
	if err != nil || again.TurnID != "turn-1" || again.State != agent.StateDone || k.rec.runs != 1 {
		t.Fatalf("repeat: %+v %v, %d runs", again, err, k.rec.runs)
	}
}

// The same key with a different request is refused, never answered with
// the first one's turn.
func TestAKeyReusedForAnotherRequestIsRefused(t *testing.T) {
	k := keyedRouter(t)
	if _, err := k.start(t, phone, "review this", "key-1"); err != nil {
		t.Fatal(err)
	}
	k.turns["turn-1"] = agent.StateRunning
	if _, err := k.start(t, phone, "something else", "key-1"); !errors.Is(err, rpc.ErrInvalidParams) {
		t.Fatalf("a different request: %v, want invalid params", err)
	}
}

// A replayed start whose turn the manager forgot answers ended when the
// turn opened a chat, and runs anew when it never did.
func TestAReplayedStartAfterItsTurnIsForgotten(t *testing.T) {
	k := keyedRouter(t)
	if _, err := k.start(t, phone, "review this", "key-1"); err != nil {
		t.Fatal(err)
	}
	if err := k.db.SetTurnChat("turn-1", "codex:abc", 1); err != nil {
		t.Fatal(err)
	}
	opened, err := k.start(t, phone, "review this", "key-1")
	if err != nil || opened.TurnID != "turn-1" || opened.State != agent.StateDone || k.rec.runs != 1 {
		t.Fatalf("with a chat: %+v %v, %d runs", opened, err, k.rec.runs)
	}

	if _, err := k.start(t, phone, "and this", "key-2"); err != nil {
		t.Fatal(err)
	}
	again, err := k.start(t, phone, "and this", "key-2")
	if err != nil || again.TurnID != "turn-3" || k.rec.runs != 3 {
		t.Fatalf("with no chat: %+v %v, %d runs", again, err, k.rec.runs)
	}
}

// An agent's key is ignored: agents don't resend, and one reusing "1"
// must not have its next message dropped.
func TestAnAgentsKeyIsIgnored(t *testing.T) {
	k := keyedRouter(t)
	agentCaller := rpc.Caller{Device: "phone", Scope: rpc.ScopeLocal, Agent: &rpc.AgentCaller{ChatID: "claude:parent"}}
	for range 2 {
		if _, err := k.start(t, agentCaller, "continue", "1"); err != nil {
			t.Fatal(err)
		}
	}
	if k.rec.runs != 2 {
		t.Fatalf("%d runs, want 2", k.rec.runs)
	}
}

// Agents aren't told about the key at all.
func TestAgentsToolSchemasLeaveOutTheKey(t *testing.T) {
	k := keyedRouter(t)
	for _, def := range k.r.ToolDefs() {
		props, _ := def.InputSchema["properties"].(map[string]any)
		if _, ok := props["idempotency_key"]; ok {
			t.Errorf("%s offers agents idempotency_key", def.Name)
		}
	}
}

// worktreeStart is chats.start's raw answer, with extra added to the params.
func (k keyed) worktreeStart(t *testing.T, key string, extra map[string]any) map[string]any {
	t.Helper()
	params := map[string]any{
		"cwd": k.root, "agent": "codex", "title": "Fix Login", "turn": map[string]any{"prompt": "fix the login"}, "idempotency_key": key,
	}
	maps.Copy(params, extra)
	b, _ := json.Marshal(params)
	raw, err := k.r.Call(context.Background(), phone, "chats.start", b)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func commitAll(t *testing.T, dir string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-q"}, {"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "first"},
	} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
}

// worktree is optional: a client that never heard of it sends no such field,
// runs in the project's folder and gets no field it doesn't know.
func TestAStartWithoutWorktreeIsAsItWas(t *testing.T) {
	k := keyedRouter(t)
	commitAll(t, k.root)
	out := k.worktreeStart(t, "key-1", nil)
	if _, sent := out["cwd"]; sent || k.rec.last.Cwd != k.root {
		t.Fatalf("answered %v, ran in %q; want the project folder and no cwd", out, k.rec.last.Cwd)
	}
}

// A resent start answers with the worktree the first made, and one whose turn
// never opened a chat runs again in that worktree rather than another.
func TestAResentWorktreeStartMakesOne(t *testing.T) {
	k := keyedRouter(t)
	commitAll(t, k.root)
	worktree := map[string]any{"worktree": "local"}
	first := k.worktreeStart(t, "key-1", worktree)
	cwd, _ := first["cwd"].(string)
	if filepath.Base(cwd) != "fix-login" || k.rec.last.Cwd != cwd {
		t.Fatalf("answered %v, ran in %q", first, k.rec.last.Cwd)
	}
	k.turns["turn-1"] = agent.StateRunning
	if again := k.worktreeStart(t, "key-1", worktree); again["cwd"] != cwd || k.rec.runs != 1 {
		t.Fatalf("repeat: %v, %d runs", again, k.rec.runs)
	}
	delete(k.turns, "turn-1")
	if anew := k.worktreeStart(t, "key-1", worktree); anew["cwd"] != cwd || anew["turn_id"] != "turn-2" || k.rec.last.Cwd != cwd {
		t.Fatalf("run again: %v in %q, want turn-2 in %q", anew, k.rec.last.Cwd, cwd)
	}
	if made, _ := filepath.Glob(filepath.Join(filepath.Dir(cwd), "*")); len(made) != 1 {
		t.Fatalf("worktrees %v, want one", made)
	}
}

// The branch the sender was shown is the start, though the folder is on another by now.
func TestAWorktreeStartTakesTheBranchItNames(t *testing.T) {
	k := keyedRouter(t)
	commitAll(t, k.root)
	git := func(args ...string) string {
		out, err := exec.Command("git", append([]string{"-C", k.root}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return string(out)
	}
	git("branch", "shown")
	git("-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "second")
	out := k.worktreeStart(t, "key-1", map[string]any{"worktree": "auto", "worktree_branch": "shown"})
	if got, want := git("rev-parse", "fix-login"), git("rev-parse", "shown"); got != want {
		t.Fatalf("started from %s, want %s (%v)", got, want, out)
	}
}

func TestWorktreeChangesReachTheAgentOnce(t *testing.T) {
	k := keyedRouter(t)
	commitAll(t, k.root)
	local := filepath.Join(k.root, "local.txt")
	if err := os.WriteFile(local, []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	params := map[string]any{"worktree": "local", "worktree_changes": true}
	first := k.worktreeStart(t, "key-1", params)
	if err := os.WriteFile(local, []byte("later"), 0o600); err != nil {
		t.Fatal(err)
	}
	k.turns["turn-1"] = agent.StateRunning
	again := k.worktreeStart(t, "key-1", params)
	if first["cwd"] != again["cwd"] || k.rec.last.Cwd == k.root || k.rec.runs != 1 {
		t.Fatalf("unexpected worktree replay: %v, %v", first, again)
	}
	if data, err := os.ReadFile(filepath.Join(k.rec.last.Cwd, "local.txt")); err != nil || string(data) != "first" {
		t.Fatalf("agent's copy: %q, %v", data, err)
	}
}
