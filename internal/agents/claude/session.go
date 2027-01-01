package claude

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/claudecode"
)

type turnOutcome struct {
	result agent.Result
	err    error
}
type liveSession struct {
	client                    *claudecode.Client
	catalog                   claudecode.InitializeResponse
	id, key, cwd, fingerprint string
	// sources is the --setting-sources it started with.
	sources []string
	release func()
	// log records background task changes at debug, which only a dev host keeps.
	log          *slog.Logger
	mu           sync.Mutex
	closed       bool
	io           *agent.TurnIO
	turnCtx      context.Context
	turnCancel   context.CancelFunc
	outcome      chan turnOutcome
	lastActivity time.Time
	mode         string
	prePlanMode  string
	allowBypass  bool
	tasks        map[string]*liveTask
	blocks       map[string]map[int]*streamBlock
	messageID    string
	calls        map[string]string
	seenResults  map[string]bool
	seenMessages map[string]bool
	deferred     *turnOutcome
	usage        agent.Usage
	lastModel    string
	// modelPinned is set while the host has moved the session off Claude's
	// default model, so a turn with no model moves it back.
	modelPinned bool
	// limits keeps the rate_limit_events this session's turns carry.
	limits            *rateLimits
	handoff           *agent.Handoff
	promptID          string
	planRejected      string
	planRejectionSeen bool
	promptSent        bool
	// steers is what was sent into the running turn, by its message's uuid.
	steers       map[string]*steered
	promptEchoed bool
	sawText      bool
	owedIdle     int
	// working is Claude's own state: true from "running" to "idle", including
	// a turn it starts by itself when a background task finishes.
	working bool
	// The running turn is one Claude started by itself (join), not a prompt.
	joined bool
	// ownTurn tells the Manager Claude started a turn by itself.
	ownTurn func()
	// adoptAsked holds back a second ownTurn until a turn binds or Claude idles.
	adoptAsked bool
	pending    int
	consumed   chan struct{}
}

func newLiveSession(id, cwd string) *liveSession {
	return &liveSession{id: id, cwd: cwd, log: slog.New(slog.DiscardHandler), lastActivity: time.Now(), tasks: map[string]*liveTask{}, consumed: make(chan struct{}), mode: "default"}
}

// send runs one turn: the prompt goes to Claude, and the turn ends with its
// result, the process exiting, or a stop.
func (s *liveSession) send(ctx context.Context, req agent.TurnRequest, io agent.TurnIO) (agent.Result, error) {
	s.mu.Lock()
	if s.closed || s.io != nil {
		s.mu.Unlock()
		return agent.Result{}, errors.New("Claude session closed")
	}
	turnCtx, outcome, finish := s.beginLocked(ctx, io)
	s.mu.Unlock()
	defer finish()
	configCtx, configCancel := context.WithTimeout(turnCtx, 20*time.Second)
	err := s.applyConfig(configCtx, req.Config)
	configCancel()
	if err != nil {
		return agent.Result{SessionID: s.id}, err
	}
	if _, model := s.selectedModel(); model != "" {
		if err := io.ReportSession(s.id, model); err != nil {
			return agent.Result{}, err
		}
	}
	message := userMessage(req, s.id)
	s.mu.Lock()
	s.handoff = req.Handoff
	s.promptID = message.UUID
	s.promptSent = true
	s.mu.Unlock()
	if err = s.client.Send(turnCtx, message); err != nil {
		return agent.Result{SessionID: s.id}, err
	}
	return s.wait(ctx, outcome)
}

// steered is a message sent into the running turn, by its queue's id.
type steered struct {
	id string
	// read is set once Claude has it, from its replay or a result naming it.
	read bool
}

// steer writes req to Claude while turnID runs. Sent during a tool, Claude
// reads it at the next step and answers it in the same result; sent while it
// writes its reply, it answers after, with a result of its own. The turn
// lasts until Claude has read everything steered into it.
func (s *liveSession) steer(ctx context.Context, turnID, id string, req agent.TurnRequest) error {
	message := userMessage(req, s.id)
	s.mu.Lock()
	running := !s.closed && s.io != nil && s.outcome != nil && s.handoff == nil && s.promptSent && s.io.TurnID == turnID
	if running {
		s.steers[message.UUID] = &steered{id: id}
	}
	s.mu.Unlock()
	if !running {
		return errors.New("no Claude turn to steer")
	}
	err := s.client.Send(ctx, message)
	if err != nil {
		s.dropSteer(message.UUID)
	}
	return err
}

// unsteer takes back a message Claude hasn't read, by its uuid. One it has
// already begun on counts as read; an older Claude can't take any back.
func (s *liveSession) unsteer(ctx context.Context, uuid string) bool {
	back, err := s.client.CancelMessage(ctx, uuid)
	if err != nil {
		return false
	}
	if back {
		s.dropSteer(uuid)
		return true
	}
	s.mu.Lock()
	io, read := s.io, s.readLocked(uuid)
	s.mu.Unlock()
	for _, id := range read {
		io.ReportRead(id)
	}
	return false
}

// dropSteer forgets a message Claude won't answer. When it was all the turn
// still waited for, the turn ends as its last result said.
func (s *liveSession) dropSteer(uuid string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.steers, uuid)
	if s.outcome != nil && s.deferred != nil && !s.working && !s.unfinishedLocked() {
		s.outcome <- *s.deferred
		s.outcome, s.deferred = nil, nil
	}
}

// unread is the uuids of the messages Claude hasn't read, by the id each was
// steered under.
func (s *liveSession) unread() map[string]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]string{}
	for uuid, m := range s.steers {
		if !m.read {
			out[m.id] = uuid
		}
	}
	return out
}

// readLocked marks steered messages read and answers the ids of the new ones.
func (s *liveSession) readLocked(uuids ...string) (ids []string) {
	for _, uuid := range uuids {
		if m := s.steers[uuid]; m != nil && !m.read {
			m.read = true
			ids = append(ids, m.id)
		}
	}
	return ids
}

// unfinishedLocked is what keeps a turn going past its result: subagents it
// runs, and messages Claude hasn't read.
func (s *liveSession) unfinishedLocked() bool {
	return s.unreadLocked() || s.awaitingSubagentsLocked()
}

func (s *liveSession) unreadLocked() bool {
	for _, m := range s.steers {
		if !m.read {
			return true
		}
	}
	return false
}

// join runs the turn Claude started by itself as the host's: it ends with
// Claude's result or idle, the process exiting, or a stop.
func (s *liveSession) join(ctx context.Context, io agent.TurnIO) (agent.Result, error) {
	s.mu.Lock()
	if s.closed || s.io != nil || !s.working {
		s.mu.Unlock()
		return agent.Result{SessionID: s.id}, nil
	}
	_, outcome, finish := s.beginLocked(ctx, io)
	s.joined = true
	s.promptSent = true
	s.mu.Unlock()
	defer finish()
	if err := io.ReportSession(s.id, ""); err != nil {
		return agent.Result{}, err
	}
	return s.wait(ctx, outcome)
}

// beginLocked binds io as the session's running turn; finish unbinds it.
func (s *liveSession) beginLocked(ctx context.Context, io agent.TurnIO) (context.Context, <-chan turnOutcome, func()) {
	turnCtx, cancel := context.WithCancel(ctx)
	s.io = &io
	s.turnCtx = turnCtx
	s.turnCancel = cancel
	s.outcome = make(chan turnOutcome, 1)
	s.blocks = map[string]map[int]*streamBlock{}
	s.messageID = ""
	s.calls = map[string]string{}
	s.seenResults = map[string]bool{}
	s.seenMessages = map[string]bool{}
	s.deferred = nil
	s.usage = agent.Usage{}
	s.planRejected = ""
	for id, task := range s.tasks {
		if task.terminal {
			delete(s.tasks, id)
		}
	}
	s.planRejectionSeen = false
	s.promptSent = false
	s.steers = map[string]*steered{}
	s.promptEchoed = false
	s.sawText = false
	s.joined = false
	s.adoptAsked = false
	finish := func() {
		cancel()
		s.mu.Lock()
		pending := s.handoff
		s.handoff = nil
		s.io = nil
		s.turnCtx = nil
		s.turnCancel = nil
		s.outcome = nil
		s.joined = false
		s.lastActivity = time.Now()
		s.mu.Unlock()
		pending.Observe("UserPromptSubmit", "missed")
	}
	return turnCtx, s.outcome, finish
}

func (s *liveSession) wait(ctx context.Context, outcome <-chan turnOutcome) (agent.Result, error) {
	select {
	case result := <-outcome:
		return result.result, result.err
	case <-s.consumed:
		return agent.Result{SessionID: s.id}, processError(s.client.Exit())
	case <-ctx.Done():
	}
	return s.stop(ctx, outcome)
}

// stop interrupts the turn once its context ends, and waits for Claude to
// unwind it; past the grace period the process is closed. An interrupt leaves
// what Claude hasn't read to run next, so that is taken back first.
func (s *liveSession) stop(ctx context.Context, outcome <-chan turnOutcome) (agent.Result, error) {
	stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stopCancel()
	go func() {
		backCtx, cancel := context.WithTimeout(stopCtx, time.Second)
		defer cancel()
		for _, uuid := range s.unread() {
			s.unsteer(backCtx, uuid)
		}
		_ = s.client.Interrupt(stopCtx)
	}()
	select {
	case <-outcome:
	case <-s.consumed:
	case <-stopCtx.Done():
		s.close()
	}
	return agent.Result{SessionID: s.id, StopReason: "cancelled"}, ctx.Err()
}

func (s *liveSession) consume() {
	defer close(s.consumed)
	for message := range s.client.Messages() {
		s.handleMessage(message)
	}
	<-s.client.Done()
	s.mu.Lock()
	if s.turnCancel != nil {
		s.turnCancel()
	}
	s.mu.Unlock()
}

func (s *liveSession) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	if s.turnCancel != nil {
		s.turnCancel()
	}
	s.mu.Unlock()
	_ = s.client.Close()
	if s.release != nil {
		s.release()
	}
}
func (s *liveSession) isClosed() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.closed }
func (s *liveSession) busyLocked() bool {
	if s.io != nil || s.pending > 0 {
		return true
	}
	for _, task := range s.tasks {
		if !task.terminal && !task.ambient {
			return true
		}
	}
	return false
}
func (s *liveSession) reapable(cutoff time.Time) bool {
	select {
	case <-s.client.Done():
		return true
	default:
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.busyLocked() && s.lastActivity.Before(cutoff)
}
func (s *liveSession) Running() (agent.RunningTurn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.io == nil || s.closed {
		return agent.RunningTurn{}, false
	}
	return agent.RunningTurn{Ctx: s.turnCtx, TurnID: s.io.TurnID, ChatID: s.key, Cwd: s.cwd, Device: s.io.Device,
		Config: liveConfig(s.io.Config, s.mode), Parent: s.io.Parent, App: s.io.App, Ask: s.ask}, true
}

// liveConfig is the turn's settings with Claude's mode as it is now, which a
// plan approved mid-turn has changed; RepoGo's tools check what's live.
func liveConfig(cfg agent.TurnConfig, mode string) agent.TurnConfig {
	switch mode {
	case "plan":
		cfg.Mode = "plan"
	case "default":
		cfg.Mode, cfg.PermissionMode = "agent", agent.PermissionApprovalRequired
	case "acceptEdits", "auto":
		cfg.Mode, cfg.PermissionMode = "agent", agent.PermissionAutoAcceptEdits
	case "bypassPermissions":
		cfg.Mode, cfg.PermissionMode = "agent", agent.PermissionFullAccess
	}
	return cfg
}
func (s *liveSession) ask(ctx context.Context, approval agent.Approval) (json.RawMessage, error) {
	s.mu.Lock()
	io, turnCtx := s.io, s.turnCtx
	if io == nil || s.closed {
		s.mu.Unlock()
		return nil, errors.New("no Claude turn is running")
	}
	s.pending++
	s.mu.Unlock()
	requestCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(turnCtx, cancel)
	defer func() { stop(); cancel(); s.mu.Lock(); s.pending--; s.mu.Unlock() }()
	return io.Ask(requestCtx, approval)
}
