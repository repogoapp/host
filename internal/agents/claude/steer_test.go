package claude

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/testwait"
)

// runningTurn is a turn the fake Claude is on, and what came of it.
type runningTurn struct {
	*runner
	chat string
	stop context.CancelFunc
	done chan error

	mu   sync.Mutex
	text strings.Builder
	read []string
}

func (r *runningTurn) said() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.text.String()
}

func (r *runningTurn) reads() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.read)
}

func (r *runningTurn) steer(t *testing.T, id, prompt string) {
	t.Helper()
	if err := r.Steer(t.Context(), "turn", id, agent.TurnRequest{ChatID: r.chat, Prompt: prompt}); err != nil {
		t.Fatal(err)
	}
}

// ends waits for the turn to end and checks what it said and read.
func (r *runningTurn) ends(t *testing.T, want error, text string, read ...string) {
	t.Helper()
	select {
	case err := <-r.done:
		if !errors.Is(err, want) {
			t.Fatalf("turn ended with %v, want %v", err, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the turn never ended; it said %q and read %v", r.said(), r.reads())
	}
	if r.said() != text || !slices.Equal(r.reads(), read) {
		t.Fatalf("turn said %q and read %v, want %q and %v", r.said(), r.reads(), text, read)
	}
}

// startTurn runs prompt until the fake Claude has said something.
func startTurn(t *testing.T, prompt string) *runningTurn {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	turn := &runningTurn{runner: directTestRunner(t), stop: cancel, done: make(chan error, 1)}
	chat := make(chan string, 1)
	io := agent.TurnIO{TurnID: "turn",
		Session: func(id, _ string) error {
			select {
			case chat <- agent.ChatID(agent.KindClaude, id):
			default:
			}
			return nil
		},
		Emit: func(e agent.Event) { turn.mu.Lock(); turn.text.WriteString(e.Text); turn.mu.Unlock() },
		Read: func(id string) { turn.mu.Lock(); turn.read = append(turn.read, id); turn.mu.Unlock() }}
	go func() {
		_, err := turn.Send(ctx, agent.TurnRequest{ChatID: "new", Cwd: t.TempDir(), Prompt: prompt}, io)
		turn.done <- err
	}()
	turn.chat = <-chat
	testwait.For(t, "the turn to start", func() bool { return turn.said() != "" })
	return turn
}

// A message steered in during a tool is answered in the turn's own result; a
// steer for any other turn, or once it has ended, is refused.
func TestSteerJoinsTheRunningTurn(t *testing.T) {
	turn := startTurn(t, "hold")
	late := agent.TurnRequest{ChatID: turn.chat, Prompt: "nope"}
	if err := turn.Steer(t.Context(), "other", "m0", late); err == nil {
		t.Fatal("a steer for another turn was taken")
	}
	turn.steer(t, "m1", "how's it going?")
	turn.ends(t, nil, "working also how's it going?", "m1")
	if err := turn.Steer(t.Context(), "turn", "m2", late); err == nil {
		t.Fatal("a steer after the turn ended was taken")
	}
}

// Claude ends its reply, then runs a message sent meanwhile with a result of
// its own. The turn lasts through both, also when Claude went idle just before
// the message reached it, so nothing queued starts alongside.
func TestTheTurnLastsUntilASteerIsAnswered(t *testing.T) {
	for _, prompt := range []string{"write", "late"} {
		t.Run(prompt, func(t *testing.T) {
			turn := startTurn(t, prompt)
			turn.steer(t, "m1", "more")
			turn.ends(t, nil, "reply then more", "m1")
		})
	}
}

// A plain interrupt leaves an unread message for Claude to run next, so a
// stop takes it back first.
func TestStopTakesBackAnUnreadSteer(t *testing.T) {
	turn := startTurn(t, "busy")
	turn.steer(t, "m1", "more")
	turn.stop()
	turn.ends(t, context.Canceled, "working")
}

// A message comes back until Claude has it, and the turn goes on without it.
func TestUnsteer(t *testing.T) {
	turn := startTurn(t, "busy")
	turn.steer(t, "m1", "more")
	if !turn.Unsteer(t.Context(), turn.chat, "m1") {
		t.Fatal("an unread message didn't come back")
	}
	if turn.Unsteer(t.Context(), turn.chat, "m1") {
		t.Fatal("it came back twice")
	}
	turn.steer(t, "m2", "finish")
	turn.ends(t, nil, "working", "m2")
	if turn.Unsteer(t.Context(), turn.chat, "m2") {
		t.Fatal("a read message came back")
	}
}

// Claude begins on a message a moment before it echoes it. Asked for it then,
// it says no, and that is the message read: it must not run as a turn too.
func TestAMessageClaudeHasBegunOnIsRead(t *testing.T) {
	turn := startTurn(t, "begun")
	turn.steer(t, "m1", "more")
	if turn.Unsteer(t.Context(), turn.chat, "m1") {
		t.Fatal("it came back")
	}
	if got := turn.reads(); !slices.Equal(got, []string{"m1"}) {
		t.Fatalf("read %v once refused, want m1", got)
	}
	turn.steer(t, "m2", "finish")
	turn.ends(t, nil, "working", "m1", "m2")
}

// Claude can fold a prompt into a turn it was already on and answer both in
// one result, which names this one only among the others.
func TestAFoldedPromptEndsWithTheResultNamingIt(t *testing.T) {
	startTurn(t, "folded").ends(t, nil, "both")
}
