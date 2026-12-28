package chatlive

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/notify"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/testwait"
)

type attentionSink struct {
	mu  sync.Mutex
	got []Attention
}

func (s *attentionSink) add(a Attention) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, a)
}

func (s *attentionSink) all() []Attention {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Attention(nil), s.got...)
}

// wait returns once n attentions arrived, or fails.
func (s *attentionSink) wait(t *testing.T, n int) []Attention {
	t.Helper()
	testwait.For(t, fmt.Sprintf("%d attentions", n), func() bool { return len(s.all()) >= n })
	return s.all()
}

func attentionHarness(t *testing.T) (*Manager, *fakeTurns, *attentionSink) {
	t.Helper()
	m, turns, _, _ := streamHarness(t)
	sink := &attentionSink{}
	m.onAttention = sink.add
	return m, turns, sink
}

// An approval, its answer and the turn's end each reach the sink, answerable,
// and the end carries what the turn said.
func TestAttentionFollowsAnAppTurn(t *testing.T) {
	m, turns, sink := attentionHarness(t)
	m.StreamTurn("claude:s1", "turn-1", "", nil)

	approval := &agent.Approval{CallID: "c1", Title: "Run ls", Kind: "execute",
		Options: []agent.ApprovalOption{{OptionID: "allow", Name: "Allow", Kind: "allow_once"}}}
	turns.ch <- agent.Event{Kind: agent.EventApprovalRequested, Approval: approval}
	turns.ch <- agent.Event{Kind: agent.EventApprovalResolved, Approval: &agent.Approval{CallID: "c1", Title: `"allow"`}}
	turns.ch <- agent.Event{Kind: agent.EventText, Text: "Looking."}
	turns.ch <- agent.Event{Kind: agent.EventToolCall, Tool: &agent.ToolCall{}}
	turns.ch <- agent.Event{Kind: agent.EventText, Text: "All done.\n\n<recap>Fixed "}
	turns.ch <- agent.Event{Kind: agent.EventText, Text: "the build.</recap>"}
	turns.ch <- agent.Event{Kind: agent.EventTurnFinished}

	got := sink.wait(t, 3)
	if got[0].Kind != AttentionApproval || got[0].Approval == nil || got[0].Approval.CallID != "c1" ||
		got[0].ChatID != "claude:s1" || got[0].TurnID != "turn-1" || !got[0].Answerable {
		t.Errorf("approval = %+v", got[0])
	}
	if got[1].Kind != AttentionResolved || got[1].CallID != "c1" || got[1].Approval != nil {
		t.Errorf("resolved = %+v", got[1])
	}
	if got[2].Kind != AttentionFinished || got[2].Summary != "Fixed the build." || !got[2].Answerable {
		t.Errorf("finished = %+v", got[2])
	}
}

// A message sent mid-turn reaches the sink as plain text, and stays out of
// the turn's summary.
func TestAttentionCarriesAMessageSentMidTurn(t *testing.T) {
	m, turns, sink := attentionHarness(t)
	m.StreamTurn("codex:s1", "turn-1", "", nil)
	turns.ch <- agent.Event{Kind: agent.EventMessage, Text: "**Approve** the prompt."}
	turns.ch <- agent.Event{Kind: agent.EventText, Text: "All done."}
	turns.ch <- agent.Event{Kind: agent.EventTurnFinished}

	got := sink.wait(t, 2)
	if got[0].Kind != AttentionMessage || got[0].Summary != "Approve the prompt." || got[0].ChatID != "codex:s1" {
		t.Errorf("message = %+v", got[0])
	}
	if got[1].Kind != AttentionFinished || got[1].Summary != "All done." {
		t.Errorf("finished = %+v", got[1])
	}
}

func TestAttentionNamesHowATurnEnded(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event agent.Event
		kind  string
		err   string
	}{
		{"stopped", agent.Event{Kind: agent.EventTurnFinished, Error: "stopped"}, AttentionStopped, ""},
		{"failed", agent.Event{Kind: agent.EventTurnFailed, Error: "rate limited"}, AttentionFailed, "rate limited"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, turns, sink := attentionHarness(t)
			m.StreamTurn("claude:s1", "turn-1", "", nil)
			turns.ch <- tc.event
			got := sink.wait(t, 1)
			if got[0].Kind != tc.kind || got[0].Error != tc.err {
				t.Errorf("attention = %+v", got[0])
			}
		})
	}
}

// A turn that only passed its prompt to another app ends without an alert:
// that app's answer is still to come.
func TestHandedOffTurnDoesNotAlert(t *testing.T) {
	m, _, sink := attentionHarness(t)
	st := &streamState{m: m, chatID: "codex:s1", turnID: "turn-1"}
	if !st.apply(agent.Event{Kind: agent.EventTurnFinished, HandedOff: true}) {
		t.Fatal("the turn did not end")
	}
	if got := sink.all(); len(got) != 0 {
		t.Errorf("attention = %+v, want none", got)
	}
}

// A recap past the display cap still reaches the summary: the final message
// is kept whole apart from the streamed text.
func TestAttentionSummaryOutlivesTheDisplayCap(t *testing.T) {
	m, turns, sink := attentionHarness(t)
	m.StreamTurn("claude:s1", "turn-1", "", nil)
	turns.ch <- agent.Event{Kind: agent.EventText, Text: strings.Repeat("a", maxStreamedChars) + "\n\n<recap>Recap at the end.</recap>"}
	turns.ch <- agent.Event{Kind: agent.EventTurnFinished}
	if got := sink.wait(t, 1); got[0].Summary != "Recap at the end." {
		t.Errorf("summary = %.40q", got[0].Summary)
	}
}

// A terminal turn's prompt is spoken but not answerable, and the tool running
// after it resolves it.
func TestAttentionFromTerminalHooks(t *testing.T) {
	m, _, sink := attentionHarness(t)
	base := notify.Notice{Agent: agent.KindClaude, SessionID: "s1", Origin: notify.OriginCLI, PromptID: "p1"}

	perm := base
	perm.Event, perm.ToolName, perm.ToolUseID = "PermissionRequest", "Bash", "tu1"
	m.attendHook(perm, "")

	post := base
	post.Event, post.ToolName, post.ToolUseID = "PostToolUse", "Bash", "tu1"
	m.attendHook(post, "")
	// A second tool with nothing pending says nothing.
	m.attendHook(post, "")

	ask := base
	ask.Event, ask.ToolName, ask.ToolUseID = "PreToolUse", "AskUserQuestion", "tu2"
	ask.ToolInput = json.RawMessage(`{"questions":[{"question":"Which one?","header":"Pick","options":[{"label":"A"},{"label":"B"}]}]}`)
	ask.Questions = notify.Questions(ask.ToolInput)
	m.attendHook(ask, "")

	stop := base
	stop.Event, stop.Status = "Stop", agent.ChatCompleted
	m.attendHook(stop, "Finished it.\n\n```ui\n<List/>\n```")

	got := sink.all()
	if len(got) != 4 {
		t.Fatalf("attentions = %+v", got)
	}
	if got[0].Kind != AttentionApproval || got[0].Answerable || got[0].Approval.CallID != "tu1" ||
		got[0].ChatID != "claude:s1" || got[0].TurnID != "p1" {
		t.Errorf("permission = %+v", got[0])
	}
	if got[1].Kind != AttentionResolved || got[1].CallID != "tu1" {
		t.Errorf("resolved = %+v", got[1])
	}
	q := got[2].Approval
	if got[2].Kind != AttentionApproval || q == nil || q.Kind != "question" || len(q.Questions) != 1 ||
		q.Questions[0].Text != "Which one?" || len(q.Questions[0].Options) != 2 {
		t.Errorf("question = %+v", got[2])
	}
	if got[3].Kind != AttentionFinished || got[3].Summary != "Finished it." || got[3].Answerable {
		t.Errorf("finished = %+v", got[3])
	}

	// The app's own turns come through the relay, not their hooks.
	app := stop
	app.Origin = notify.OriginApp
	m.attendHook(app, "")
	if n := len(sink.all()); n != 4 {
		t.Errorf("an app turn's hook produced attention: %d", n)
	}
}

type twoPeers struct{ ids []device.ID }

func (p twoPeers) Identity() *device.Identity { return &device.Identity{ID: "host-1"} }
func (p twoPeers) Peers() []device.Peer {
	out := make([]device.Peer, len(p.ids))
	for i, id := range p.ids {
		out[i] = device.Peer{ID: id}
	}
	return out
}

type sentCapture struct {
	mu   sync.Mutex
	sent map[device.ID][]string
}

func (c *sentCapture) Send(to device.ID, method string, _ []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent[to] = append(c.sent[to], method)
	return nil
}

func everyone(ids ...device.ID) func() []device.ID {
	return func() []device.ID { return ids }
}

// A client on this machine is no peer, yet lists chats: it hears each row move.
func TestAnnounceReachesLocalClients(t *testing.T) {
	a, local := device.ID("aa"), device.ID("desktop")
	cap := &sentCapture{sent: map[device.ID][]string{}}
	NewAnnouncer(twoPeers{ids: []device.ID{a}}, emit.New(cap, everyone(a, local), slog.Default()), nil, noLabel, slog.Default()).
		Announce(store.Change{Removed: []store.ChatID{"claude:s2"}})
	for _, id := range []device.ID{a, local} {
		if got := cap.sent[id]; len(got) != 1 || got[0] != "chats.removed" {
			t.Errorf("%s got %v, want one chats.removed", id, got)
		}
	}
}

// Attention is not a room's: every paired device hears it, watching the chat
// or not.
func TestAttentionReachesEveryPairedDevice(t *testing.T) {
	a, b := device.ID("aa"), device.ID("bb")
	cap := &sentCapture{sent: map[device.ID][]string{}}
	NewAnnouncer(twoPeers{ids: []device.ID{a, b}}, emit.New(cap, everyone(a, b), slog.Default()), nil, noLabel, slog.Default()).
		Attention(Attention{ChatID: "claude:s1", Kind: AttentionFinished})
	for _, id := range []device.ID{a, b} {
		if got := cap.sent[id]; len(got) != 1 || got[0] != "chats.attention" {
			t.Errorf("%s got %v", id, got)
		}
	}
}

// A store change reaches every paired device as the row it names now reads,
// or as a removal; a row gone since the commit is skipped.
func TestAnnounceSendsRowsAndRemovalsToEveryPairedDevice(t *testing.T) {
	a, b := device.ID("aa"), device.ID("bb")
	cap := &sentCapture{sent: map[device.ID][]string{}}
	db, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.SetStatus("claude:s1", "/tmp/s1", agent.ChatIdle, time.Now(), store.TurnObservation{}); err != nil {
		t.Fatal(err)
	}
	NewAnnouncer(twoPeers{ids: []device.ID{a, b}}, emit.New(cap, everyone(a, b), slog.Default()), db, noLabel, slog.Default()).
		Announce(store.Change{Changed: []store.ChatID{"claude:s1", "claude:gone"}, Removed: []store.ChatID{"claude:s2"}})
	for _, id := range []device.ID{a, b} {
		if got := cap.sent[id]; len(got) != 2 || got[0] != "chats.changed" || got[1] != "chats.removed" {
			t.Errorf("%s got %v", id, got)
		}
	}
}

func noLabel(agent.Kind, string) string { return "" }
