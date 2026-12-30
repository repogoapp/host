package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/ids"
)

type TurnState string

const (
	StateQueued  TurnState = "queued"
	StateRunning TurnState = "running"
	StateDone    TurnState = "done"
	StateFailed  TurnState = "failed"
	StateStopped TurnState = "stopped"
)

type TurnStatus struct {
	TurnID string    `json:"turn_id"`
	ChatID string    `json:"chat_id"`
	Agent  Kind      `json:"agent"`
	Cwd    string    `json:"cwd"`
	Prompt string    `json:"prompt"`
	State  TurnState `json:"state"`

	// The model the device asked for; the transcript later says which ran.
	Model string `json:"model,omitempty"`
	// The permission the turn runs with. Off the wire: it is for the chat
	// row, as Claude records it only on a prompt line a long turn buries.
	PermissionMode PermissionMode `json:"-"`
	// The title a new chat was started with. Off the wire: it is for the chat
	// row and the agent's files, and no device reads it back from a turn.
	Title string `json:"-"`
	// The chat whose agent started this one. Off the wire: it is written to
	// the chat's marks once the chat has its id.
	Parent string `json:"-"`
	// The outside app that sent the turn. Off the wire: signing the app out
	// stops its turns.
	App string `json:"-"`
	// The device that sent the turn, empty for one no phone sent (a
	// schedule, a plugin). Off the wire: its alerts go to that phone alone.
	Device device.ID `json:"-"`
	// Off the wire: chats.streaming carries them to the chat's watchers.
	Attachments []Attachment `json:"-"`

	SessionID          string  `json:"session_id,omitempty"`
	ProviderStopReason *string `json:"provider_stop_reason,omitempty"`
	Error              string  `json:"error,omitempty"`
	Usage              *Usage  `json:"usage,omitempty"`

	QueuedAt  time.Time  `json:"queued_at"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`

	EventCount int `json:"event_count"`

	// The prompt the turn is blocked on, so a device that arrives late (voice
	// starting) learns it from turns.list without having watched the chat.
	Approval *Approval `json:"approval,omitempty"`
}

// StoredTurn is a turn waiting in its chat's queue as state.db keeps it:
// enough to run it after a restart.
type StoredTurn struct {
	TurnID   string
	QueuedAt time.Time
	// Restored after a restart: it waits for Send Now instead of running.
	Held    bool
	Request TurnRequest
	// Problem is why the turn could not start, "" for one only waiting.
	Problem string
}

// Manager owns turn lifecycle: queueing, sequencing, fan-out, and stop. Turns
// are serialized per ChatID and concurrent across chats, a product rule.
type Manager struct {
	log      *slog.Logger
	adapters map[Kind]Adapter
	hooks    Hooks

	updateUntil time.Time
	reserving   map[string]bool // chat ids held while a fresh session is committed

	// Held across a queue change and its save, so saves land in the order the
	// changes were made. Taken before mu.
	queueMu sync.Mutex

	mu      sync.Mutex
	turns   map[string]*turn
	waiting map[string]chan json.RawMessage // "<turnID>\x00<callID>" -> the answer
	running map[string]*turn                // chat id -> the turn currently executing
	pending map[string][]*turn              // chat id -> FIFO of queued turns

	// Closed and replaced each time a chat's running turn ends, so StopAll
	// can wait for the set to empty.
	ended chan struct{}
}

// Hooks is who hears about turns; every one is required.
type Hooks struct {
	// Session is told when a turn learns which conversation it belongs to. One
	// hook for the whole Manager: a per-turn registry would be a second place to leak from.
	Session func(TurnStatus)
	// Status is told a chat's state as its running turn moves.
	Status func(TurnStatus, ChatStatus, time.Time)
	// SaveQueue keeps a chat's queue after every change to it (an enqueue, an
	// edit, a drop, a start, a rekey), so a restart restores it and devices
	// read its count from the chat's row.
	SaveQueue func(chatID string, queued []StoredTurn) error
	// HookAlias maps a provider session to its running slot, or "" if closed.
	HookAlias func(string) string
	// Open settles the session of a queued turn whose chat has changed agents
	// or is about to, then starts it with StartQueued or SwitchQueued. Nil
	// never changes one.
	Open func(ctx context.Context, turnID string, req TurnRequest) error
}

func NewManager(log *slog.Logger, hooks Hooks, adapters ...Adapter) *Manager {
	m := &Manager{
		log:      log,
		hooks:    hooks,
		adapters: make(map[Kind]Adapter, len(adapters)),
		turns:    make(map[string]*turn),
		running:  make(map[string]*turn),
		pending:  make(map[string][]*turn),
		waiting:  make(map[string]chan json.RawMessage),
		ended:    make(chan struct{}),
	}
	for _, a := range adapters {
		m.adapters[a.Kind()] = a
		if j, ok := a.(Joiner); ok {
			j.OwnTurns(m.adopt)
		}
	}
	return m
}

// adopt runs a turn the agent started by itself as one of the Manager's, so
// it streams, stops and holds later sends in its chat's queue like a sent one.
func (m *Manager) adopt(native, cwd string) {
	kind, sessionID, ok := SplitChatID(native)
	joiner, joins := m.adapters[kind].(Joiner)
	if !ok || !joins {
		return
	}
	m.queueMu.Lock()
	m.mu.Lock()
	chatID := native
	if m.hooks.HookAlias != nil {
		chatID = m.hooks.HookAlias(native)
		if chatID == "" {
			m.mu.Unlock()
			m.queueMu.Unlock()
			return
		}
	}
	t := m.newTurn(TurnRequest{ChatID: chatID, Cwd: cwd, Agent: kind, SessionID: sessionID}, ids.New(), time.Now())
	running := m.running[chatID]
	updating := time.Now().Before(m.updateUntil) || m.reserving[chatID]
	if running == nil && !updating {
		m.turns[t.status.TurnID] = t
		m.running[chatID] = t
	}
	m.mu.Unlock()
	m.queueMu.Unlock()
	if running != nil || updating {
		t.cancel()
		m.log.Info("agent's own turn not adopted", "chat", chatID, "running", running != nil, "updating", updating)
		return
	}
	m.log.Info("adopted the agent's own turn", "turn", t.status.TurnID, "chat", chatID)
	go m.execute(t, func(ctx context.Context, _ TurnRequest, io TurnIO) (Result, error) {
		return joiner.Join(ctx, native, io)
	})
}

// queuedLocked is a chat's queue as state.db keeps it. Called with m.mu held.
func (m *Manager) queuedLocked(chatID string) []StoredTurn {
	q := m.pending[chatID]
	out := make([]StoredTurn, 0, len(q))
	for _, t := range q {
		out = append(out, StoredTurn{TurnID: t.status.TurnID, QueuedAt: t.status.QueuedAt, Held: t.held, Request: t.req, Problem: t.problem})
	}
	return out
}

// holdLocked holds every turn waiting in a chat's queue, so none starts until
// Send Now; false when all already were. Called with m.mu held.
func (m *Manager) holdLocked(chatID string) bool {
	changed := false
	for _, t := range m.pending[chatID] {
		changed = changed || !t.held
		t.held = true
	}
	return changed
}

// saveQueue keeps a chat's queue as captured. Called with m.queueMu held and
// m.mu not. A failed save leaves the queue running from memory.
func (m *Manager) saveQueue(chatID string, queued []StoredTurn) {
	if err := m.hooks.SaveQueue(chatID, queued); err != nil {
		m.log.Error("saving the queue failed", "chat", chatID, "err", err)
	}
}

func (m *Manager) statusChanged(status TurnStatus, activity ChatStatus, at time.Time) {
	m.mu.Lock()
	if status.SessionID == "" {
		if turn := m.turns[status.TurnID]; turn != nil {
			status.SessionID = turn.req.SessionID
		}
	}
	active := m.running[status.ChatID]
	// Cancelling a queued turn must not replace the running turn's chat state.
	current := active == nil || active.status.TurnID == status.TurnID
	m.mu.Unlock()
	if current && status.SessionID != "" {
		m.hooks.Status(status, activity, at)
	}
}

// noteSession records the provider's conversation id and re-keys new chats so
// later sends queue on that id. The reported model replaces the requested one;
// another report for the same session only updates the model.
func (m *Manager) noteSession(t *turn, sessionID, model string) {
	if sessionID == "" {
		return
	}
	t.mu.Lock()
	newModel := model != "" && model != t.status.Model
	if newModel {
		t.status.Model = model
	}
	if t.status.SessionID == sessionID {
		status, activity := t.status, t.chatStatus
		t.mu.Unlock()
		if newModel {
			m.statusChanged(status, activity, time.Now())
		}
		return
	}
	first := t.status.SessionID == ""
	t.status.SessionID = sessionID
	old := t.status.ChatID
	if t.req.SessionID == "" {
		t.status.ChatID = ChatID(t.req.Agent, sessionID)
	}
	status := t.status
	activity := t.chatStatus
	t.mu.Unlock()

	var rekeyed []TurnStatus
	m.queueMu.Lock()
	m.mu.Lock()
	moved := false
	var oldQueue, newQueue []StoredTurn
	if status.ChatID != old && m.running[old] == t {
		delete(m.running, old)
		m.running[status.ChatID] = t
		if q := m.pending[old]; len(q) > 0 {
			for _, queued := range q {
				// Behind the turn that opened the conversation, so they continue it.
				queued.req.ChatID, queued.req.SessionID = status.ChatID, sessionID
				queued.mu.Lock()
				queued.status.ChatID = status.ChatID
				rekeyed = append(rekeyed, queued.status)
				queued.mu.Unlock()
			}
			m.pending[status.ChatID] = append(q, m.pending[status.ChatID]...)
			delete(m.pending, old)
			moved, oldQueue, newQueue = true, m.queuedLocked(old), m.queuedLocked(status.ChatID)
		}
	}
	m.mu.Unlock()
	if moved {
		m.saveQueue(old, oldQueue)
		m.saveQueue(status.ChatID, newQueue)
	}
	m.queueMu.Unlock()
	if first {
		m.hooks.Session(status)
	}
	m.statusChanged(status, activity, time.Now())
	for _, queued := range rekeyed {
		m.statusChanged(queued, ChatQueued, time.Now())
	}
}

// Agent is one agent a turn can name and, when it cannot run here, why not.
type Agent struct {
	Kind      Kind   `json:"kind"`
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

// Agents is every adapter's availability, sorted by kind.
func (m *Manager) Agents() []Agent {
	out := make([]Agent, 0, len(m.adapters))
	for k, a := range m.adapters {
		entry := Agent{Kind: k, Available: true}
		if err := a.Available(); err != nil {
			entry.Available, entry.Reason = false, err.Error()
		}
		out = append(out, entry)
	}
	slices.SortFunc(out, func(x, y Agent) int { return strings.Compare(string(x.Kind), string(y.Kind)) })
	return out
}

// stallTimeout force-settles a turn whose agent has gone silent, or a wedged
// bridge leaves it running forever. Generous because a long tool call is normal.
const (
	stallTimeout = 10 * time.Minute
	stallSweep   = 30 * time.Second
)

var ErrNotFound = errkind.New(errkind.NotFound, "turn not found")

// ErrInvalidTurn is a request the caller got wrong, never a host failure.
var ErrInvalidTurn = errkind.New(errkind.Invalid, "invalid turn request")

// SweepStalled cancels turns that have produced nothing for stallTimeout.
// Cancelling rather than settling so execute() settles through its normal path.
func (m *Manager) SweepStalled() int {
	cutoff := time.Now().Add(-stallTimeout)

	m.mu.Lock()
	var stalled []*turn
	for _, t := range m.running {
		if t.lastEventBefore(cutoff) {
			stalled = append(stalled, t)
		}
	}
	m.mu.Unlock()

	for _, t := range stalled {
		m.log.Warn("abandoning stalled turn", "turn", t.status.TurnID, "agent", t.req.Agent,
			"silent_for", stallTimeout)
		t.mu.Lock()
		t.stalled = true
		t.mu.Unlock()
		t.cancel()
	}
	return len(stalled)
}

// Watch runs the stall sweeper until ctx ends.
func (m *Manager) Watch(ctx context.Context) {
	ticker := time.NewTicker(stallSweep)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.SweepStalled()
		}
	}
}

// Send accepts a turn. It runs immediately if its chat is idle, otherwise it
// waits behind that chat's queue. Availability is checked here so a caller
// learns the CLI is missing at submit time rather than from a failed turn.
func (m *Manager) Send(req TurnRequest) (TurnStatus, error) {
	return m.send(req, nil)
}

// checkRequest names a chat for a turn without one and finds its agent here.
func (m *Manager) checkRequest(req *TurnRequest) (Adapter, error) {
	if strings.TrimSpace(req.Prompt) == "" && len(req.Attachments) == 0 {
		return nil, fmt.Errorf("%w: prompt is required", ErrInvalidTurn)
	}
	if req.Cwd == "" {
		return nil, fmt.Errorf("%w: cwd is required", ErrInvalidTurn)
	}
	if req.ChatID == "" {
		req.ChatID = ids.New()
	}
	adapter, ok := m.adapters[req.Agent]
	if !ok {
		return nil, fmt.Errorf("%w: unknown agent %q", ErrInvalidTurn, req.Agent)
	}
	return adapter, adapter.Available()
}

func (m *Manager) send(req TurnRequest, change *switchRequest) (TurnStatus, error) {
	adapter, err := m.checkRequest(&req)
	if err != nil {
		return TurnStatus{}, err
	}
	t := m.newTurn(req, ids.New(), time.Now())
	if change != nil {
		// A finished turn can stay in the manager long after dispatch.
		t.req.Handoff = nil
		if err := m.claimSession(req.ChatID); err != nil {
			t.cancel()
			return TurnStatus{}, err
		}
		defer m.releaseSession(req.ChatID)
		reply, err := m.openTurn(t, req, adapter, change)
		if err != nil {
			t.cancel()
		}
		return reply, err
	}
	reply, err := m.enqueue(t, false)
	if err != nil {
		t.cancel()
		return TurnStatus{}, err
	}
	if reply.State == StateRunning {
		go m.execute(t, adapter.Send)
	}
	return reply, nil
}

func (m *Manager) enqueue(t *turn, reserved bool) (TurnStatus, error) {
	req := t.req
	m.queueMu.Lock()
	defer m.queueMu.Unlock()
	m.mu.Lock()
	if !reserved && m.reserving[req.ChatID] {
		m.mu.Unlock()
		return TurnStatus{}, ErrReserving
	}
	if time.Now().Before(m.updateUntil) {
		m.mu.Unlock()
		return TurnStatus{}, ErrUpdating
	}
	start := m.running[req.ChatID] == nil
	if reserved && !start {
		m.mu.Unlock()
		return TurnStatus{}, ErrReserving
	}
	m.turns[t.status.TurnID] = t
	var queue []StoredTurn
	opened := t.opening
	if start {
		m.running[req.ChatID] = t
		if opened {
			queue = m.dequeueLocked(req.ChatID, t)
		}
	} else {
		m.pending[req.ChatID] = append(m.pending[req.ChatID], t)
		queue = m.queuedLocked(req.ChatID)
	}
	m.mu.Unlock()
	if !start || opened {
		m.saveQueue(req.ChatID, queue)
	}

	reply := t.snapshot()
	m.statusChanged(reply, ChatQueued, reply.QueuedAt)
	if start {
		reply.State = StateRunning
	}
	return reply, nil
}

// The manager serializes by chat alias. Agent processes are keyed by their
// native session, including when a different agent owns the original alias.
func (req TurnRequest) forAdapter() TurnRequest {
	if req.SessionID != "" {
		req.ChatID = ChatID(req.Agent, req.SessionID)
	}
	return req
}

// newTurn is a turn waiting to run. Its context exists from the start so a
// Stop that lands before execute picks the turn up still cancels it.
func (m *Manager) newTurn(req TurnRequest, turnID string, queuedAt time.Time) *turn {
	ctx, cancel := context.WithCancel(context.Background())
	return &turn{
		req:        req,
		ctx:        ctx,
		cancel:     cancel,
		subs:       make(map[chan Event]struct{}),
		chatStatus: ChatQueued,
		onStatus:   m.statusChanged,
		status: TurnStatus{
			TurnID:   turnID,
			ChatID:   req.ChatID,
			Agent:    req.Agent,
			Cwd:      req.Cwd,
			Prompt:   req.Prompt,
			Model:    req.Config.Model,
			State:    StateQueued,
			QueuedAt: queuedAt,

			PermissionMode: req.Config.PermissionMode,
			Title:          req.Title,
			Parent:         req.Parent,
			App:            req.App,
			Device:         req.Device,
			Attachments:    req.Attachments,
		},
	}
}

// How long an agent may take to accept input into its running turn before
// the input queues instead.
const steerTimeout = 10 * time.Second

// Steer adds req to its chat's running turn when the agent reads input
// mid-turn. Anything else, a refusal included, sends it as Send does;
// steered says which, so a device never shows a steer that did not land.
func (m *Manager) Steer(req TurnRequest) (status TurnStatus, steered bool, err error) {
	if strings.TrimSpace(req.Prompt) == "" && len(req.Attachments) == 0 {
		return TurnStatus{}, false, fmt.Errorf("%w: prompt is required", ErrInvalidTurn)
	}
	m.mu.Lock()
	t := m.running[req.ChatID]
	m.mu.Unlock()
	steerer, ok := m.adapters[req.Agent].(Steerer)
	if t != nil && ok && t.req.Agent == req.Agent {
		running := t.snapshot()
		ctx, cancel := context.WithTimeout(t.ctx, steerTimeout)
		err := steerer.Steer(ctx, running.TurnID, req.forAdapter())
		cancel()
		if err == nil {
			return running, true, nil
		}
		m.log.Info("steer refused; queueing", "chat", req.ChatID, "turn", running.TurnID, "err", err)
	}
	status, err = m.Send(req)
	return status, false, err
}

// ErrNotQueued answers RemoveQueued or EditQueued for a turn that has already started
// (or ended): a queue row acted on late must not stop the turn it became.
var ErrNotQueued = errkind.New(errkind.Invalid, "turn is no longer queued")

// Stop cancels a running turn, holding its chat's queue, or drops a queued one.
// It also stops the chats that turn's agent started: a child left running is
// the parent's work carrying on after the user said stop.
func (m *Manager) Stop(turnID string) error {
	m.mu.Lock()
	t, ok := m.turns[turnID]
	m.mu.Unlock()
	if !ok {
		return ErrNotFound
	}
	s := t.snapshot()
	if err := m.stop(turnID, false); err != nil {
		return err
	}
	if s.State == StateRunning {
		m.stopChildren(s.ChatID)
	}
	return nil
}

// StopChat stops a chat's turn, adopted ones included, and every turn of the
// chats its agent started, even one still waiting for its chat id. ErrNotFound
// means nothing was: a turn in the user's terminal is theirs to stop.
func (m *Manager) StopChat(chatID string) error {
	m.mu.Lock()
	own := m.running[chatID]
	m.mu.Unlock()
	stopped := m.stopChildren(chatID)
	if own == nil {
		if stopped {
			return nil
		}
		return ErrNotFound
	}
	return m.Stop(own.snapshot().TurnID)
}

// stopChildren stops every queued or running turn whose chat chatID's agent
// started, and theirs in turn. It reports whether any was stopped.
func (m *Manager) stopChildren(chatID string) bool {
	m.mu.Lock()
	all := make([]*turn, 0, len(m.turns))
	for _, t := range m.turns {
		all = append(all, t)
	}
	m.mu.Unlock()

	stopped := false
	for _, t := range all {
		s := t.snapshot()
		if s.Parent != chatID || (s.State != StateQueued && s.State != StateRunning) {
			continue
		}
		if err := m.Stop(s.TurnID); err == nil {
			stopped = true
		} else if !errors.Is(err, ErrNotFound) {
			m.log.Warn("stopping a child chat's turn failed", "chat", chatID, "turn", s.TurnID, "err", err)
		}
	}
	return stopped
}

// Respond answers a pending approval.
func (m *Manager) Respond(turnID, callID string, answer json.RawMessage) error {
	m.mu.Lock()
	ch, ok := m.waiting[turnID+"\x00"+callID]
	m.mu.Unlock()
	if !ok {
		return ErrNotFound
	}
	select {
	case ch <- answer:
		return nil
	default:
		// Already answered. Idempotent by design: a retried tap must not error,
		// and this is the one choke point every agent passes through.
		return nil
	}
}

// EditQueued replaces the prompt of a turn still waiting in its chat's queue,
// keeping its place. Decided under advance's queue lock: changed before it
// starts, or refused with ErrNotQueued.
func (m *Manager) EditQueued(turnID, prompt string) error {
	if strings.TrimSpace(prompt) == "" {
		return fmt.Errorf("%w: prompt is required", ErrInvalidTurn)
	}
	m.queueMu.Lock()
	defer m.queueMu.Unlock()
	m.mu.Lock()
	t, ok := m.turns[turnID]
	if !ok {
		m.mu.Unlock()
		return ErrNotFound
	}
	chatID := t.snapshot().ChatID
	queued := false
	for _, p := range m.pending[chatID] {
		if p == t {
			queued = true
			break
		}
	}
	if !queued {
		m.mu.Unlock()
		return ErrNotQueued
	}
	t.req.Prompt = prompt
	t.mu.Lock()
	t.status.Prompt = prompt
	t.mu.Unlock()
	queue := m.queuedLocked(chatID)
	m.mu.Unlock()
	m.saveQueue(chatID, queue)
	return nil
}

// RemoveQueued drops a turn only while it still waits in its chat's queue.
func (m *Manager) RemoveQueued(turnID string) error { return m.stop(turnID, true) }

func (m *Manager) stop(turnID string, queuedOnly bool) error {
	m.queueMu.Lock()
	defer m.queueMu.Unlock()
	m.mu.Lock()
	t, ok := m.turns[turnID]
	if !ok {
		m.mu.Unlock()
		return ErrNotFound
	}

	// A turn still in its chat's queue has no process to kill and nothing else
	// will settle it. Once advance has popped it, execute owns it: cancel only.
	chatID := t.snapshot().ChatID
	q := m.pending[chatID]
	queued := false
	for i, p := range q {
		if p == t {
			m.pending[chatID] = append(q[:i], q[i+1:]...)
			queued = true
			break
		}
	}
	if queuedOnly && !queued {
		m.mu.Unlock()
		return ErrNotQueued
	}
	// Stopping the running turn holds the queue behind it.
	changed := queued || (m.running[chatID] == t && m.holdLocked(chatID))
	var queue []StoredTurn
	if changed {
		queue = m.queuedLocked(chatID)
	}
	m.mu.Unlock()
	if changed {
		m.saveQueue(chatID, queue)
	}

	t.cancel()
	if queued {
		t.settle(StateStopped, "stopped before it started", nil, "")
		m.forget(t)
	}
	return nil
}

// endedTurnRetention keeps a settled turn's replay around long enough for a
// late subscriber or status poll, then frees its event history.
const endedTurnRetention = 5 * time.Minute

func (m *Manager) forget(t *turn) {
	id := t.status.TurnID
	time.AfterFunc(endedTurnRetention, func() {
		m.mu.Lock()
		delete(m.turns, id)
		m.mu.Unlock()
	})
}

// asker surfaces an approval and blocks the agent until someone answers; the
// CLI waits on the reply, so returning early would let it act.
func (m *Manager) asker(t *turn) func(context.Context, Approval) (json.RawMessage, error) {
	return func(ctx context.Context, a Approval) (json.RawMessage, error) {
		key := t.status.TurnID + "\x00" + a.CallID
		ch := make(chan json.RawMessage, 1)

		m.mu.Lock()
		m.waiting[key] = ch
		m.mu.Unlock()
		defer func() {
			m.mu.Lock()
			delete(m.waiting, key)
			m.mu.Unlock()
		}()

		t.publish(Event{Kind: EventApprovalRequested, Approval: &a})

		select {
		case <-ctx.Done():
			// The turn was stopped or the process died. Declining is the only
			// safe answer for an agent that is still waiting. The card goes
			// too: a tap on it would answer nothing.
			t.withdraw(a.CallID)
			return nil, ctx.Err()
		case answer := <-ch:
			t.publish(Event{Kind: EventApprovalResolved, Approval: &Approval{CallID: a.CallID, Title: string(answer)}})
			return answer, nil
		}
	}
}

func (m *Manager) Status(turnID string) (TurnStatus, error) {
	m.mu.Lock()
	t, ok := m.turns[turnID]
	m.mu.Unlock()
	if !ok {
		return TurnStatus{}, ErrNotFound
	}
	return t.snapshot(), nil
}

func (m *Manager) List() []TurnStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]TurnStatus, 0, len(m.turns))
	for _, t := range m.turns {
		out = append(out, t.snapshot())
	}
	return out
}

// Subscribe replays everything the turn has emitted so far, then streams the
// rest, so a caller cannot lose the beginning. The channel closes when the
// turn ends; call unsubscribe when done.
func (m *Manager) Subscribe(turnID string) (<-chan Event, func(), error) {
	m.mu.Lock()
	t, ok := m.turns[turnID]
	m.mu.Unlock()
	if !ok {
		return nil, nil, ErrNotFound
	}
	ch, unsub := t.subscribe()
	return ch, unsub, nil
}

// Wait blocks until the turn ends or ctx does, then reports where it stands
// and the agent's last message: the text after its last tool call. A turn
// ended longer ago than endedTurnRetention is ErrNotFound.
func (m *Manager) Wait(ctx context.Context, turnID string) (TurnStatus, string, error) {
	for {
		events, unsubscribe, err := m.Subscribe(turnID)
		if err != nil {
			return TurnStatus{}, "", err
		}
		var reply strings.Builder
		for open := true; open; {
			var e Event
			select {
			case <-ctx.Done():
				open = false
			case e, open = <-events:
			}
			switch e.Kind {
			case EventText:
				reply.WriteString(e.Text)
			case EventToolCall, EventToolResult:
				reply.Reset()
			}
		}
		unsubscribe()
		status, err := m.Status(turnID)
		// A subscriber that falls behind is dropped mid-turn: subscribe again.
		if err != nil || status.EndedAt != nil || ctx.Err() != nil {
			return status, strings.TrimSpace(reply.String()), err
		}
	}
}

// execute runs t with run, an adapter's Send or Join, and settles it.
func (m *Manager) execute(t *turn, run func(context.Context, TurnRequest, TurnIO) (Result, error)) {
	m.begin(t)
	res, err := run(t.ctx, t.req.forAdapter(), m.turnIO(t))
	m.finish(t, res, err)
}

func (m *Manager) begin(t *turn) {
	now := time.Now()
	t.mu.Lock()
	t.status.State = StateRunning
	t.status.StartedAt = &now
	_, status, activity, at := t.appendLocked(Event{Kind: EventTurnStarted})
	t.mu.Unlock()

	// Send the prompt before "working", or watchers draw the reply under the
	// last one. Older phones mistake a file-only prompt for a turn the agent
	// started itself, so for that one "working" goes first.
	if t.req.SessionID != "" && strings.TrimSpace(t.req.Prompt) != "" {
		m.noteSession(t, t.req.SessionID, "")
	} else {
		t.onStatus(status, activity, at)
	}

	m.log.Info("turn started",
		"turn", t.status.TurnID, "chat", t.req.ChatID, "agent", t.req.Agent, "cwd", t.req.Cwd)
}

func (m *Manager) turnIO(t *turn) TurnIO {
	return TurnIO{
		Emit:     t.publish,
		Activity: t.activity,
		Ask:      m.asker(t),
		Session:  func(id, model string) error { m.noteSession(t, id, model); return nil },
		TurnID:   t.status.TurnID,
		Device:   t.req.Device,
		Config:   t.req.Config,
		Parent:   t.req.Parent,
		App:      t.req.App,
	}
}

func (m *Manager) finish(t *turn, res Result, err error) {
	wasCancelled := t.ctx.Err() != nil
	t.cancel()

	// Re-read: the session callback may have renamed the chat.
	chatID := t.snapshot().ChatID

	t.mu.Lock()
	stalled := t.stalled
	if res.StopReason != "" {
		t.status.ProviderStopReason = &res.StopReason
	}
	t.mu.Unlock()

	// Logged as well as published, so a log can tell a finished turn from one
	// blocked on an unanswered permission prompt.
	logSettled := func(state TurnState, reason string) {
		fields := []any{
			"turn", t.status.TurnID, "chat", chatID,
			"state", state, "took", time.Since(*t.status.StartedAt).Round(time.Millisecond),
		}
		if reason != "" {
			fields = append(fields, "err", reason)
		}
		m.log.Info("turn settled", fields...)
	}

	switch {
	case stalled:
		reason := fmt.Sprintf("agent produced nothing for %v", stallTimeout)
		logSettled(StateFailed, reason)
		t.settle(StateFailed, reason, res.Usage, res.SessionID)
	case (err != nil && wasCancelled) || res.StopReason == "cancelled":
		logSettled(StateStopped, "stopped")
		t.settle(StateStopped, "stopped", res.Usage, res.SessionID)
	case err != nil:
		logSettled(StateFailed, err.Error())
		t.settle(StateFailed, err.Error(), res.Usage, res.SessionID)
	default:
		logSettled(StateDone, "")
		t.settle(StateDone, "", res.Usage, res.SessionID)
	}

	m.forget(t)
	m.advance(chatID)
}

// advance starts the next turn queued for a chat that is not held. Running it
// in a fresh goroutine keeps chains of queued turns from nesting execute() frames.
func (m *Manager) advance(chatID string) {
	m.queueMu.Lock()
	defer m.queueMu.Unlock()
	m.mu.Lock()
	delete(m.running, chatID)
	close(m.ended)
	m.ended = make(chan struct{})
	start := m.nextLocked(chatID)
	m.mu.Unlock()
	start()
}

// next starts what an idle chat has queued. Called with m.queueMu held.
func (m *Manager) next(chatID string) {
	m.mu.Lock()
	start := m.nextLocked(chatID)
	m.mu.Unlock()
	start()
}

// nextLocked takes an idle chat's first turn that is not held. The caller
// runs start once m.mu is released, still holding m.queueMu.
func (m *Manager) nextLocked(chatID string) (start func()) {
	if m.running[chatID] != nil || m.reserving[chatID] {
		return func() {}
	}
	q := m.pending[chatID]
	if len(q) == 0 {
		delete(m.pending, chatID)
		return func() {}
	}
	i := slices.IndexFunc(q, func(t *turn) bool { return !t.held })
	if i < 0 {
		return func() {}
	}
	next := q[i]
	if m.straysLocked(chatID, next) {
		m.reserveLocked(chatID, next)
		return func() { go m.openQueued(chatID, next, false) }
	}
	m.pending[chatID] = slices.Delete(q, i, i+1)
	m.running[chatID] = next
	queue := m.queuedLocked(chatID)
	return func() {
		m.saveQueue(chatID, queue)
		go m.execute(next, m.adapters[next.req.Agent].Send)
	}
}

// Restore puts the turns a previous run left queued back in their chats'
// queues, held: each waits for Send Now. A queue under a temporary id waited
// behind a first turn the restart ended, so no chat shows it; it is dropped.
func (m *Manager) Restore(queues map[string][]StoredTurn) {
	m.queueMu.Lock()
	defer m.queueMu.Unlock()
	for chatID, stored := range queues {
		if _, _, ok := SplitChatID(chatID); !ok {
			m.saveQueue(chatID, nil)
			continue
		}
		m.mu.Lock()
		for _, st := range stored {
			if _, ok := m.adapters[st.Request.Agent]; !ok {
				continue
			}
			t := m.newTurn(st.Request, st.TurnID, st.QueuedAt)
			t.held, t.problem = true, st.Problem
			m.turns[st.TurnID] = t
			m.pending[chatID] = append(m.pending[chatID], t)
		}
		queue := m.queuedLocked(chatID)
		m.mu.Unlock()
		m.saveQueue(chatID, queue)
	}
}

// SendQueued starts a queued turn now with the request it was queued with:
// Send Now. Only while its chat runs nothing, since a chat runs one turn at a
// time; device is who pressed it, for the tools that drive that phone.
func (m *Manager) SendQueued(turnID string, device device.ID) (TurnStatus, error) {
	t, opens, err := m.takeQueued(turnID, device)
	if err != nil {
		return TurnStatus{}, err
	}
	if opens {
		if err := m.openQueued(t.snapshot().ChatID, t, true); err != nil {
			return TurnStatus{}, err
		}
	}
	reply := t.snapshot()
	if reply.State == StateQueued {
		reply.State = StateRunning
	}
	return reply, nil
}

// takeQueued starts a queued turn, or reserves its chat for one that opens a
// session first.
func (m *Manager) takeQueued(turnID string, device device.ID) (t *turn, opens bool, err error) {
	m.queueMu.Lock()
	defer m.queueMu.Unlock()
	m.mu.Lock()
	if time.Now().Before(m.updateUntil) {
		m.mu.Unlock()
		return nil, false, ErrUpdating
	}
	t = m.turns[turnID]
	if t == nil {
		m.mu.Unlock()
		return nil, false, ErrNotFound
	}
	chatID := t.snapshot().ChatID
	q := m.pending[chatID]
	i := slices.Index(q, t)
	if i < 0 {
		m.mu.Unlock()
		return nil, false, ErrNotQueued
	}
	if m.running[chatID] != nil || m.reserving[chatID] {
		m.mu.Unlock()
		return nil, false, fmt.Errorf("%w: the chat is running a turn; this one waits its turn", ErrInvalidTurn)
	}
	// A restored turn can refer to a session outside this chat.
	opens = m.straysLocked(chatID, t)
	if resolve := m.hooks.HookAlias; !opens && resolve != nil && (t.req.SessionID == "" || resolve(ChatID(t.req.Agent, t.req.SessionID)) != chatID) {
		m.mu.Unlock()
		return nil, false, ErrInvalidTurn
	}
	adapter := m.adapters[t.req.Agent]
	if err := adapter.Available(); err != nil {
		m.mu.Unlock()
		return nil, false, err
	}
	t.held, t.problem = false, ""
	t.req.Device = device
	t.mu.Lock()
	t.status.Device = device
	t.mu.Unlock()
	if opens {
		m.reserveLocked(chatID, t)
		m.mu.Unlock()
		return t, true, nil
	}
	m.pending[chatID] = slices.Delete(q, i, i+1)
	m.running[chatID] = t
	queue := m.queuedLocked(chatID)
	m.mu.Unlock()
	m.saveQueue(chatID, queue)
	go m.execute(t, adapter.Send)
	return t, false, nil
}
