package chatlive

import (
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/internal/turnsummary"
)

// Token-level streaming of a turn the host is running; the file tail only sees
// finished messages. Snapshots, not deltas: each push carries the whole message
// so far, so duplicates and missed pushes self-heal.

const (
	// Fast enough to read as typing, slow enough that a phone is not repainting
	// on every token.
	streamInterval = 150 * time.Millisecond

	// A runaway turn must not stream forever into a client's memory.
	maxStreamedChars = 200_000
)

// TurnStream is the slice of the agent Manager this package needs.
type TurnStream interface {
	Subscribe(turnID string) (<-chan agent.Event, func(), error)
}

// StreamTurn relays an in-flight turn's text, and the message it answers, to
// everyone watching this chat. It publishes the start before returning, after
// the previous turn's final push. Turns started in the user's own terminal
// still arrive whole on the file tail.
func (m *Manager) StreamTurn(chatID store.ChatID, turnID, prompt string, attachments []agent.Attachment) {
	events, cancel, err := m.turns.Subscribe(turnID)
	if err != nil {
		m.log.Debug("chatlive: cannot stream turn", "turn", turnID, "err", err)
		return
	}
	done := make(chan struct{})
	m.mu.Lock()
	previous := m.streaming[chatID]
	m.streaming[chatID] = done
	m.mu.Unlock()
	if previous != nil {
		<-previous
	}
	st := &streamState{m: m, chatID: chatID, turnID: turnID, prompt: prompt, attachments: attachments, leading: true}
	// Subscribe answers with the whole replay already buffered, the turn's
	// start first.
	if len(events) > 0 {
		st.apply(<-events)
	}
	go func() {
		m.relay(st, events, cancel)
		m.mu.Lock()
		if m.streaming[chatID] == done {
			delete(m.streaming, chatID)
		}
		m.mu.Unlock()
		close(done)
	}()
}

func (m *Manager) relay(st *streamState, events <-chan agent.Event, cancel func()) {
	defer func() { cancel() }()

	ticker := time.NewTicker(streamInterval)
	defer ticker.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case event, ok := <-events:
			if ok {
				if st.apply(event) {
					return
				}
				continue
			}
			// Closed before the turn's end: this relay fell behind, as when a
			// phone stopped reading, and was dropped.
			cancel()
			var missed []agent.Event
			events, cancel, missed = m.rejoin(st.turnID, st.seq)
			if len(missed) == 0 {
				st.push(true)
				return
			}
			m.log.Info("chatlive: caught up with a turn", "turn", st.turnID, "missed", len(missed))
			for _, event := range withoutSettledApprovals(missed) {
				if st.apply(event) {
					return
				}
			}
		case <-ticker.C:
			if st.dirty {
				st.push(false)
			}
		}
	}
}

// rejoin subscribes to turnID again and takes what it emitted past seq off the
// replay. None missed means the turn is gone: a dropped subscriber always
// missed the event that dropped it.
func (m *Manager) rejoin(turnID string, seq uint64) (<-chan agent.Event, func(), []agent.Event) {
	events, cancel, err := m.turns.Subscribe(turnID)
	if err != nil {
		m.log.Debug("chatlive: cannot rejoin turn", "turn", turnID, "err", err)
		return nil, func() {}, nil
	}
	// Subscribe answers with the whole replay already buffered.
	var missed []agent.Event
	for range len(events) {
		if event := <-events; event.Seq > seq {
			missed = append(missed, event)
		}
	}
	return events, cancel, missed
}

// withoutSettledApprovals leaves out each approval that was asked and settled
// within events, so catching up doesn't alert for one nobody can answer.
func withoutSettledApprovals(events []agent.Event) []agent.Event {
	asked, settled := map[string]bool{}, map[string]bool{}
	over := false
	for _, e := range events {
		switch {
		case e.Kind == agent.EventTurnFinished || e.Kind == agent.EventTurnFailed:
			over = true
		case e.Approval == nil:
		case e.Kind == agent.EventApprovalRequested:
			asked[e.Approval.CallID] = true
		case e.Kind == agent.EventApprovalResolved && asked[e.Approval.CallID]:
			settled[e.Approval.CallID] = true
		}
	}
	return slices.DeleteFunc(events, func(e agent.Event) bool {
		if e.Approval == nil {
			return false
		}
		return settled[e.Approval.CallID] || over && e.Kind == agent.EventApprovalRequested
	})
}

// streamState is one relayed turn's snapshot so far.
type streamState struct {
	m      *Manager
	chatID store.ChatID
	turnID string

	prompt      string
	attachments []agent.Attachment

	// seq is the last event applied: where to pick up after being dropped.
	seq uint64

	text  strings.Builder
	dirty bool

	// Prose resuming after a tool call is a new paragraph; the deltas carry
	// no message boundary, and the file tail saves them as separate blocks.
	breakPending bool
	// final is the turn's last message so far, kept whole past the display
	// cap: the turn's summary reads it, and a recap sits at its end.
	final strings.Builder

	// The first token tells the user anything is happening, so it does not
	// wait for the timer.
	leading bool

	// Stamped from the events, since Subscribe replays from the start.
	timing streamTiming
}

func (st *streamState) push(done bool) {
	st.m.pushStream(st.chatID, Streaming{TurnID: st.turnID, Text: st.text.String(), Done: done,
		Prompt: st.prompt, Attachments: st.attachments, streamTiming: st.timing})
	st.dirty = false
}

// apply folds one event into the snapshot, pushing at once what must not wait
// for the timer, and reports whether the turn ended.
func (st *streamState) apply(event agent.Event) bool {
	m, chatID, turnID := st.m, st.chatID, st.turnID
	st.seq = event.Seq
	switch event.Kind {
	case agent.EventTurnStarted:
		st.timing.StartedAt = event.At
		// Nothing to show yet, but the device that just started the turn needs
		// something to stop.
		st.push(false)

	case agent.EventText:
		if st.breakPending && st.text.Len() > 0 {
			if !strings.HasSuffix(st.text.String(), "\n") {
				st.text.WriteString("\n\n")
			}
		}
		if st.breakPending {
			st.final.Reset()
		}
		st.breakPending = false
		st.final.WriteString(event.Text)
		if st.text.Len() < maxStreamedChars {
			st.text.WriteString(event.Text)
		}
		st.dirty = true
		st.timing.Thinking = false
		if st.leading {
			st.leading = false
			st.timing.noteFirstFrame(event.At)
			st.push(false)
		}

	case agent.EventReasoning:
		// Thinking and tool use are the agent working: the first one flips the
		// client from "Waiting" at once.
		st.breakPending = true
		if st.timing.noteFirstFrame(event.At) {
			st.timing.Thinking = true
			st.push(false)
		}

	case agent.EventToolCall:
		st.breakPending = true
		if st.timing.noteFirstFrame(event.At) || st.timing.Thinking {
			st.timing.Thinking = false
			st.push(false)
		}

	case agent.EventMessage:
		st.breakPending = true
		m.attend(Attention{ChatID: string(chatID), TurnID: turnID, Kind: AttentionMessage,
			Summary: turnsummary.Prose(event.Text), Answerable: true})

	case agent.EventApprovalRequested:
		// A delayed approval is indistinguishable from a hung agent.
		m.pushApproval(chatID, turnID, event.Approval)
		m.attend(Attention{ChatID: string(chatID), TurnID: turnID, Kind: AttentionApproval,
			Approval: event.Approval, Answerable: true})

	case agent.EventApprovalResolved:
		// Answered here or elsewhere; every other device drops its copy.
		m.pushApproval(chatID, turnID, nil)
		if event.Approval != nil {
			m.attend(Attention{ChatID: string(chatID), TurnID: turnID, Kind: AttentionResolved,
				CallID: event.Approval.CallID, Answerable: true})
		}

	case agent.EventTurnFinished, agent.EventTurnFailed:
		// One last snapshot so the final words do not wait for the file tail.
		m.pushApproval(chatID, turnID, nil)
		st.timing.EndedAt, st.timing.Thinking = event.At, false
		st.timing.StopReason = stopReason(event)
		st.push(true)
		// Its last tool calls go out now, not on the file tail's next poll.
		m.Nudge(chatID)
		if !event.HandedOff {
			m.attend(ended(chatID, turnID, st.timing.StopReason, event.Error, st.final.String(), true))
		}
		return true
	}
	return false
}

// stopReason names how a turn ended in the client's terms: nothing for a clean
// finish, "stopped" for a cancel, "failed" for anything else.
func stopReason(event agent.Event) string {
	switch {
	case event.Error == "stopped":
		// A stop settles as a finished turn carrying this text, not a failed one.
		return "stopped"
	case event.Kind == agent.EventTurnFailed:
		return "failed"
	default:
		return ""
	}
}

// fullEvery bounds how long a device that missed a push shows stale text:
// between whole snapshots, pushes carry only what the text gained.
const fullEvery = 5 * time.Second

// A stream orders terminal frames with Stop and deltas with their base. Never
// wait for a chat's lock or send to its watchers while holding Manager.mu.
type chatStream struct {
	chatID store.ChatID
	users  int // includes waiters, under Manager.mu
	mu     sync.Mutex
	last   streamSent
}

func (m *Manager) lockStream(chatID store.ChatID) *chatStream {
	m.mu.Lock()
	s := m.streams[chatID]
	if s == nil {
		s = &chatStream{chatID: chatID}
		m.streams[chatID] = s
	}
	s.users++
	m.mu.Unlock()
	s.mu.Lock()
	return s
}

func (m *Manager) unlockStream(s *chatStream) {
	m.mu.Lock()
	s.users--
	if s.users == 0 && s.last == (streamSent{}) {
		delete(m.streams, s.chatID)
	}
	m.mu.Unlock()
	s.mu.Unlock()
}

// streamSent is what a chat's last push left its watchers holding.
type streamSent struct {
	turnID string
	bytes  int
	fullAt time.Time
}

// pushStream sends a chat's text to its watchers and keeps it whole as the
// room's state. It only grows within a turn, so a push sends what it gained;
// a turn's first and last push, and one every fullEvery, send all of it.
func (m *Manager) pushStream(chatID store.ChatID, snapshot Streaming) {
	s := m.lockStream(chatID)
	defer m.unlockStream(s)
	m.publishStream(s, snapshot)
}

// publishStream holds the chat's lock through delivery so offsets stay in order.
func (m *Manager) publishStream(s *chatStream, snapshot Streaming) {
	// A recap is for the chat list and the voice agent; the chat never draws it.
	snapshot.Text = turnsummary.Visible(snapshot.Text, snapshot.Done)
	snapshot.ChatID = string(s.chatID)
	now := m.now()
	prev := s.last
	if prev != (streamSent{}) && prev.turnID == snapshot.TurnID && !snapshot.Done && len(snapshot.Text) >= prev.bytes && now.Sub(prev.fullAt) < fullEvery {
		snapshot.delta, snapshot.from = true, prev.bytes
	} else {
		prev.fullAt = now
	}
	sent := m.emit.Publish(chatRoom(s.chatID), snapshot, func(cur emit.Event, ok bool) emit.Verdict {
		// A closing snapshot for another turn than the room's must not clear
		// the one that is.
		if snapshot.Done && ok && cur.(Streaming).TurnID != snapshot.TurnID {
			return emit.Pass
		}
		return emit.Keep
	})
	switch {
	case snapshot.Done:
		s.last = streamSent{}
	case sent:
		s.last = streamSent{turnID: snapshot.TurnID, bytes: len(snapshot.Text), fullAt: prev.fullAt}
	}
}

// pushApproval forwards a permission prompt, or withdraws it with nil. It is
// room state until answered: the answering device usually opened the chat
// after the notification fired.
func (m *Manager) pushApproval(chatID store.ChatID, turnID string, approval *agent.Approval) {
	prompt := Approval{
		ChatID:   string(chatID),
		TurnID:   turnID,
		Approval: approval,
	}
	m.emit.Publish(chatRoom(chatID), prompt, func(cur emit.Event, ok bool) emit.Verdict {
		// Nothing of this turn's to withdraw; a stale clear must not reach
		// devices that were never shown a prompt.
		if approval == nil && (!ok || cur.(Approval).TurnID != turnID) {
			return emit.Drop
		}
		return emit.Keep
	})
}

// streamTiming is the turn's clock in Unix milliseconds, host time throughout
// so the settled duration is server-vs-server and a phone's drift only moves
// the live count. Zero is "not yet".
type streamTiming struct {
	// The Manager started running the turn.
	StartedAt int64 `json:"started_at,omitempty"`

	// The agent first did something — text, thinking, or a tool call. Until
	// this the client shows "Waiting on agent"; from it, "Working for".
	FirstFrameAt int64 `json:"first_frame_at,omitempty"`

	// The agent has only thought so far: "Thinking for" rather than "Working
	// for". Off for good at its first text or tool call.
	Thinking bool `json:"thinking,omitempty"`

	EndedAt int64 `json:"ended_at,omitempty"`

	// "stopped" or "failed"; empty for a clean finish. Only set with Done.
	StopReason string `json:"stop_reason,omitempty"`
}

// noteFirstFrame records the first sign of work. Reports whether this was it.
func (t *streamTiming) noteFirstFrame(at int64) bool {
	if t.FirstFrameAt != 0 {
		return false
	}
	if at == 0 {
		at = time.Now().UnixMilli()
	}
	t.FirstFrameAt = at
	return true
}
