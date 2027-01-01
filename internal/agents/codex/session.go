package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/codexappserver"
)

// How long an interrupted turn may unwind before the process is closed; past
// this, a turn still running would interleave with the next one.
const stopGrace = 5 * time.Second

// How long after a message a turn that goes on takes to show it: Codex ends
// one within milliseconds of its last message.
const replyGrace = time.Second

// How long Codex may take to accept a held message.
const steerTimeout = 10 * time.Second

type turnOutcome struct {
	result agent.Result
	err    error
}

// liveSession is one chat's thread, alive across its turns: on a
// `codex app-server` of its own, or on Codex's background server, which the
// terminal and desktop app share (shared). A turn binds itself for as long
// as it runs and receives everything the thread emits meanwhile; anything
// outside a turn is dropped, and the rollout shows it.
type liveSession struct {
	client                    *codexappserver.Client
	id, key, cwd, fingerprint string
	release                   func()
	consumed                  chan struct{}
	shared                    bool
	// The RepoGo tools token the thread was opened with.
	toolToken string
	// Records the Codex turns this session runs, for the hooks they fire.
	owned *ownedTurns

	mu     sync.Mutex
	closed bool
	// What the thread runs with, which plan mode must repeat.
	model, effort string
	// defaultModel is the model Codex runs when none is picked, read once.
	defaultModel string
	pending      int
	lastActivity time.Time

	io         *agent.TurnIO
	turnCtx    context.Context
	turnCancel context.CancelFunc
	outcome    chan turnOutcome
	// Codex's id for the bound turn; empty until turn/start answers, when
	// named closes. Codex can stream before that answer is read.
	turnID string
	named  chan struct{}
	// Turns that completed before turn/start answered with their id.
	finished map[string]codexappserver.Turn
	failure  string
	usage    agent.Usage
	names    map[string]string
	own      map[string]bool
	// Messages streaming as deltas, each with its marker filter.
	streamed map[string]*markerFilter
	changes  map[string]json.RawMessage
	// reply is the message Codex is writing, or wrote within replyGrace. What
	// is steered meanwhile waits in held, oldest first.
	reply string
	held  []heldSteer
	// steers are the messages being given to Codex. A turn ends only once each
	// is answered, or one Codex took would count as unread and run again.
	steers sync.WaitGroup
}

// heldSteer is a message waiting to be steered in, by its queue's id.
type heldSteer struct {
	id  string
	req agent.TurnRequest
}

func newLiveSession(cwd string) *liveSession {
	return &liveSession{cwd: cwd, consumed: make(chan struct{}), lastActivity: time.Now()}
}

// send runs one turn: turn/start, then the turn ends with turn/completed,
// the process exiting, or a stop.
func (s *liveSession) send(ctx context.Context, req agent.TurnRequest, io agent.TurnIO) (agent.Result, error) {
	// The app names no model when the user picks the default, and the thread
	// keeps the last one it ran: move one set off the default back to it.
	if req.Config.Model == "" && !req.Config.KeepModel {
		s.mu.Lock()
		current := s.model
		s.mu.Unlock()
		if current != "" {
			if model := s.defaultModelFor(ctx); model != "" && model != current {
				req.Config.Model = model
			}
		}
	}
	s.mu.Lock()
	if s.closed || s.io != nil {
		s.mu.Unlock()
		return agent.Result{}, errors.New("Codex session closed")
	}
	turnCtx, cancel := context.WithCancel(ctx)
	s.io, s.turnCtx, s.turnCancel = &io, turnCtx, cancel
	s.outcome = make(chan turnOutcome, 1)
	s.turnID, s.failure = "", ""
	s.named = make(chan struct{})
	s.finished = map[string]codexappserver.Turn{}
	s.usage = agent.Usage{}
	s.names, s.own, s.streamed = map[string]string{}, map[string]bool{}, map[string]*markerFilter{}
	s.changes = map[string]json.RawMessage{}
	s.reply, s.held = "", nil
	outcome := s.outcome
	params := s.turnParams(req)
	// The one requested, else the one thread/start said Codex runs.
	model := s.model
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.io, s.turnCtx, s.turnCancel, s.outcome = nil, nil, nil, nil
		s.reply, s.held = "", nil
		s.lastActivity = time.Now()
		s.mu.Unlock()
		s.steers.Wait()
		cancel()
	}()
	if err := io.ReportSession(s.id, model); err != nil {
		return agent.Result{}, err
	}
	if err := s.inject(turnCtx, req.Handoff); err != nil {
		return agent.Result{SessionID: s.id}, err
	}
	turn, err := s.client.TurnStart(turnCtx, params)
	if err != nil {
		return agent.Result{SessionID: s.id}, fmt.Errorf("start Codex turn: %w", withStderr(err, s.client))
	}
	if s.owned != nil {
		s.owned.add(turn.ID)
	}
	s.mu.Lock()
	s.turnID = turn.ID
	close(s.named)
	if done, ok := s.finished[turn.ID]; ok {
		s.completeLocked(done)
	}
	s.mu.Unlock()
	select {
	case result := <-outcome:
		return result.result, result.err
	case <-s.consumed:
		return agent.Result{SessionID: s.id}, processError(s.client.Exit())
	case <-ctx.Done():
	}
	return s.stop(ctx, turn.ID, outcome)
}

// steer adds req to the bound turn when it is turnID, waiting for Codex to
// name it. Codex drops a message it is writing when steered and starts it
// again, so one sent meanwhile is held until that message is done.
func (s *liveSession) steer(ctx context.Context, turnID, id string, req agent.TurnRequest) error {
	s.mu.Lock()
	io, turnCtx, named := s.io, s.turnCtx, s.named
	s.mu.Unlock()
	if io == nil || io.TurnID != turnID {
		return errors.New("no Codex turn to steer")
	}
	select {
	case <-named:
	case <-turnCtx.Done():
		return errors.New("no Codex turn to steer")
	case <-ctx.Done():
		return ctx.Err()
	}
	s.mu.Lock()
	bound, codexTurn := s.io == io, s.turnID
	if bound && s.reply != "" {
		s.held = append(s.held, heldSteer{id, req})
		s.mu.Unlock()
		return nil
	}
	if !bound {
		s.mu.Unlock()
		return errors.New("no Codex turn to steer")
	}
	s.steers.Add(1)
	s.mu.Unlock()
	defer s.steers.Done()
	return s.steerNow(ctx, io, codexTurn, id, req)
}

// steerNow sends req to Codex, which puts it in the thread at once. It never
// retries another turn's id: a mismatch means the turn has ended.
func (s *liveSession) steerNow(ctx context.Context, io *agent.TurnIO, codexTurn, id string, req agent.TurnRequest) error {
	_, err := s.client.TurnSteer(ctx, codexappserver.SteerParams{
		ThreadID: s.id, ExpectedTurnID: codexTurn, Input: prompt(req), ClientUserMessageID: uuid.NewString(),
	})
	if err == nil {
		io.ReportRead(id)
	}
	return err
}

// unsteer takes back a held message; one Codex has can't be.
func (s *liveSession) unsteer(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.held, func(h heldSteer) bool { return h.id == id })
	if i < 0 {
		return false
	}
	s.held = slices.Delete(s.held, i, i+1)
	return true
}

// wrote steers in what waited for the message itemID, unless the turn ended
// with it or Codex is already on the next. One Codex refuses waits on, for
// the next message or the turn's end.
func (s *liveSession) wrote(itemID string) {
	time.Sleep(replyGrace)
	s.mu.Lock()
	if s.reply != itemID || s.io == nil {
		s.mu.Unlock()
		return
	}
	io, turnCtx, codexTurn, held := s.io, s.turnCtx, s.turnID, s.held
	s.reply, s.held = "", nil
	s.steers.Add(1)
	s.mu.Unlock()
	defer s.steers.Done()
	for _, h := range held {
		ctx, cancel := context.WithTimeout(turnCtx, steerTimeout)
		err := s.steerNow(ctx, io, codexTurn, h.id, h.req)
		cancel()
		if err != nil {
			s.mu.Lock()
			if s.io == io {
				s.held = append(s.held, h)
			}
			s.mu.Unlock()
		}
	}
}

// stop interrupts the turn once its context ends, and waits for Codex to
// complete it as interrupted; past the grace period the process is closed.
func (s *liveSession) stop(ctx context.Context, turnID string, outcome <-chan turnOutcome) (agent.Result, error) {
	stopCtx, stopCancel := context.WithTimeout(context.WithoutCancel(ctx), stopGrace)
	defer stopCancel()
	go func() { _ = s.client.TurnInterrupt(stopCtx, s.id, turnID) }()
	select {
	case <-outcome:
	case <-s.consumed:
	case <-stopCtx.Done():
		s.close()
	}
	return agent.Result{SessionID: s.id, StopReason: "cancelled"}, ctx.Err()
}

// defaultModelFor is the model Codex runs for this folder when none is
// picked, as its catalog marks it; empty when Codex doesn't say.
func (s *liveSession) defaultModelFor(ctx context.Context) string {
	s.mu.Lock()
	known := s.defaultModel
	s.mu.Unlock()
	if known != "" {
		return known
	}
	ask, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	models, err := s.client.Raw(ask, "model/list", map[string]any{})
	if err != nil {
		return ""
	}
	config, _ := s.client.Raw(ask, "config/read", map[string]any{"cwd": s.cwd})
	catalog, err := catalogFrom(map[string]json.RawMessage{"models": models, "config": config})
	if err != nil {
		return ""
	}
	model := catalog.DefaultModel
	for _, m := range catalog.Models {
		if model == "" && m.Default {
			model = m.ID
		}
	}
	s.mu.Lock()
	s.defaultModel = model
	s.mu.Unlock()
	return model
}

// turnParams maps the turn's settings onto turn/start. They stick for the
// thread's later turns, so plan mode is set or cleared on every turn.
func (s *liveSession) turnParams(req agent.TurnRequest) codexappserver.TurnParams {
	cfg := req.Config
	p := codexappserver.TurnParams{ThreadID: s.id, Input: prompt(req), Model: cfg.Model, Effort: cfg.ReasoningLevel}
	switch cfg.PermissionMode {
	case agent.PermissionApprovalRequired:
		p.ApprovalPolicy, p.SandboxPolicy = "on-request", &codexappserver.SandboxPolicy{Type: "readOnly"}
	case agent.PermissionAutoAcceptEdits:
		p.ApprovalPolicy, p.SandboxPolicy = "on-request", &codexappserver.SandboxPolicy{Type: "workspaceWrite"}
	case agent.PermissionFullAccess:
		p.ApprovalPolicy, p.SandboxPolicy = "never", &codexappserver.SandboxPolicy{Type: "dangerFullAccess"}
	}
	if p.ApprovalPolicy != "" {
		// Left out, Codex may have a model answer its requests (auto_review).
		p.ApprovalsReviewer = "user"
	}
	p.ServiceTierForTurn = "default"
	if cfg.FastMode {
		p.ServiceTierForTurn = "fast"
	}
	if cfg.Model != "" {
		s.model = cfg.Model
	}
	if cfg.ReasoningLevel != "" {
		s.effort = cfg.ReasoningLevel
	}
	// The mode needs a model to run; without one Codex keeps its own.
	if s.model != "" {
		mode := &codexappserver.CollaborationMode{Mode: "default"}
		if cfg.Mode == "plan" {
			mode.Mode = "plan"
		}
		mode.Settings.Model = s.model
		if s.effort != "" {
			effort := s.effort
			mode.Settings.ReasoningEffort = &effort
		}
		p.CollaborationMode = mode
	}
	return p
}

// prompt is the turn's input: its text, each image by path so Codex sees
// the pixels, and every other file as a mention it can open.
func prompt(req agent.TurnRequest) []codexappserver.Input {
	var input []codexappserver.Input
	if req.Prompt != "" {
		input = append(input, codexappserver.Input{Type: "text", Text: req.Prompt})
	}
	for _, a := range req.Attachments {
		if a.IsImage() {
			input = append(input, codexappserver.Input{Type: "localImage", Path: a.Path})
			continue
		}
		input = append(input, codexappserver.Input{Type: "mention", Name: a.Name, Path: a.Path})
	}
	return input
}

// completeLocked settles the bound turn from Codex's final word on it.
func (s *liveSession) completeLocked(turn codexappserver.Turn) {
	if s.outcome == nil {
		return
	}
	usage := s.usage
	result := agent.Result{SessionID: s.id, StopReason: turn.Status, Usage: &usage}
	var err error
	switch turn.Status {
	case "interrupted":
		result.StopReason = "cancelled"
	case "failed":
		message := s.failure
		if turn.Error != nil && turn.Error.Message != "" {
			message = turn.Error.Message
		}
		if message == "" {
			message = "Codex turn failed"
		}
		err = errors.New(message)
	}
	select {
	case s.outcome <- turnOutcome{result: result, err: err}:
	default:
	}
}

func processError(exit codexappserver.Exit) error {
	if exit.Err != nil {
		return fmt.Errorf("Codex exited (%d): %w", exit.Code, exit.Err)
	}
	return fmt.Errorf("Codex exited (%d)", exit.Code)
}

// consume reads the thread's notifications until the process exits, which
// ends the bound turn.
func (s *liveSession) consume() {
	defer close(s.consumed)
	for n := range s.client.Notifications() {
		s.handle(n)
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

// othersTurn reports a shared session with no turn of its own bound: what
// the thread does now, another client of the server started.
func (s *liveSession) othersTurn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shared && s.io == nil
}

func (s *liveSession) isClosed() bool { s.mu.Lock(); defer s.mu.Unlock(); return s.closed }
func (s *liveSession) busyLocked() bool {
	return s.io != nil || s.pending > 0
}

// reapable reports a session that is finished with: idle past the cutoff, or
// a process that exited while nobody was using it.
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

// Running is the turn bound to this process, for RepoGo's tools.
func (s *liveSession) Running() (agent.RunningTurn, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.io == nil || s.closed {
		return agent.RunningTurn{}, false
	}
	return agent.RunningTurn{Ctx: s.turnCtx, TurnID: s.io.TurnID, ChatID: s.key, Cwd: s.cwd, Device: s.io.Device,
		Config: s.io.Config, Parent: s.io.Parent, App: s.io.App, Ask: s.ask}, true
}

// ask blocks on a person for the bound turn. Codex resolving the request, or
// the turn ending, withdraws it.
func (s *liveSession) ask(ctx context.Context, approval agent.Approval) (json.RawMessage, error) {
	s.mu.Lock()
	io, turnCtx := s.io, s.turnCtx
	if io == nil || s.closed {
		s.mu.Unlock()
		return nil, errors.New("no Codex turn is running")
	}
	s.pending++
	s.mu.Unlock()
	requestCtx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(turnCtx, cancel)
	defer func() { stop(); cancel(); s.mu.Lock(); s.pending--; s.mu.Unlock() }()
	return io.Ask(requestCtx, approval)
}

// emit hands an event to the bound turn; with none bound it is dropped.
func (s *liveSession) emit(e agent.Event) {
	s.mu.Lock()
	io := s.io
	s.mu.Unlock()
	if io != nil {
		io.Emit(e)
	}
}
