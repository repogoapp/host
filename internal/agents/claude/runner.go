package claude

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/claudecode"
)

type runner struct {
	deps       agent.Dependencies
	pool       agent.SessionPool[*liveSession]
	executable func() string
	home       string
	// account is Claude's .claude.json, where it keeps each folder's trust.
	account string
	// trust is each repo's answer kept until restart: every Not now, and a
	// Trust in the home folder, which isn't saved.
	trust agent.TrustAnswers
	// adopt is the Manager's, set once as it starts: see agent.Joiner.
	adopt func(chatID, cwd string)
	// limits is the account's latest limits, as chat turns report them.
	limits *rateLimits
}

func (r *runner) Kind() agent.Kind { return agent.KindClaude }
func (r *runner) Available() error {
	if r.deps.Context == nil || r.deps.Log == nil {
		return errors.New("Claude direct runner requires host context and logger")
	}
	if _, err := exec.LookPath(r.executable()); err != nil {
		return errors.New("Claude CLI not installed")
	}
	return nil
}
func (r *runner) Close() { r.pool.Close() }

func (r *runner) Send(ctx context.Context, req agent.TurnRequest, io agent.TurnIO) (agent.Result, error) {
	// Picked before the trust question, which needs the chat's id to reach a phone.
	id := req.SessionID
	if id == "" {
		id = uuid.NewString()
	}
	if err := io.ReportSession(id, ""); err != nil {
		return agent.Result{}, err
	}
	s, err := r.acquireSession(ctx, req, id, r.settingSources(ctx, req, io, id))
	if err != nil {
		return agent.Result{}, err
	}
	defer r.pool.Release(s.key, s)
	req.SelectHandoff(r.deps.Tools, s.release != nil)
	result, err := s.send(ctx, req, io)
	if err != nil {
		r.pool.Retire(s.key, s)
	}
	return result, err
}

// Steer writes req into the chat's running turn turnID. Claude reads it once
// its current step ends and answers it in the same turn. An error means it
// was not written, so the Manager queues it instead.
func (r *runner) Steer(ctx context.Context, turnID, id string, req agent.TurnRequest) error {
	s, ok := r.pool.Get(req.ChatID)
	if !ok {
		return errors.New("no Claude session for the chat")
	}
	defer r.pool.Release(req.ChatID, s)
	return s.steer(ctx, turnID, id, req)
}

// Unsteer takes back a message Claude hasn't read.
func (r *runner) Unsteer(ctx context.Context, chatID, id string) bool {
	s, ok := r.pool.Get(chatID)
	if !ok {
		return false
	}
	defer r.pool.Release(chatID, s)
	uuid, ok := s.unread()[id]
	return ok && s.unsteer(ctx, uuid)
}

func (r *runner) Delegating(chatID string) bool {
	s, ok := r.pool.Get(chatID)
	if !ok {
		return false
	}
	defer r.pool.Release(chatID, s)
	select {
	case <-s.client.Done():
		return false
	default:
		return s.delegating()
	}
}

func (r *runner) OwnTurns(adopt func(chatID, cwd string)) { r.adopt = adopt }

// Join runs the turn Claude started by itself in chatID's process, between
// the host's turns, so it streams and stops as the host's own.
func (r *runner) Join(ctx context.Context, chatID string, io agent.TurnIO) (agent.Result, error) {
	s, ok := r.pool.Get(chatID)
	if !ok {
		return agent.Result{}, errors.New("Claude session closed")
	}
	defer r.pool.Release(chatID, s)
	return s.join(ctx, io)
}

func (r *runner) acquireSession(ctx context.Context, req agent.TurnRequest, newID string, sources []string) (*liveSession, error) {
	epoch := r.pool.Epoch()
	var servers []agent.MCPServer
	if r.deps.MCP != nil {
		servers = r.deps.MCP(ctx, req.Cwd)
	}
	own := r.deps.Tools != nil && r.deps.Tools.On(req.Cwd)
	var instructions string
	if r.deps.Instructions != nil {
		instructions = r.deps.Instructions(req)
	}
	raw, _ := json.Marshal(struct {
		Servers      []agent.MCPServer
		Own          bool
		Instructions string
		Sources      []string
	}{servers, own, instructions, sources})
	sum := sha256.Sum256(raw)
	fingerprint := hex.EncodeToString(sum[:])
	if s, ok := r.pool.Get(req.ChatID); ok {
		s.mu.Lock()
		matches := s.cwd == req.Cwd && (req.SessionID == "" || req.SessionID == s.id)
		busy := s.busyLocked()
		// Restarting a busy session for a new setup would kill its background
		// work, so it keeps the old setup; the first turn after the work ends
		// restarts it with the new one.
		// Never with broader settings than the turn may load.
		reuse := matches && !s.closed && (s.fingerprint == fingerprint || busy && slices.Equal(s.sources, sources))
		s.mu.Unlock()
		if reuse {
			select {
			case <-s.client.Done():
			default:
				return s, nil
			}
		}
		if busy {
			r.pool.Release(req.ChatID, s)
			return nil, errors.New("Claude session changed while background work is active; stop or wait for it to finish")
		}
		if matches && req.SessionID == "" {
			req.SessionID = s.id
		}
		r.pool.Retire(req.ChatID, s)
	}
	s, err := r.startSession(ctx, req, newID, servers, own, instructions, sources)
	if err != nil {
		return nil, err
	}
	s.fingerprint, s.sources = fingerprint, sources
	if !r.pool.Put(epoch, s.key, s, s.reapable, s.close) {
		s.close()
		return nil, errors.New("Claude session closed during startup")
	}
	go func() {
		<-s.client.Done()
		exit := s.client.Exit()
		r.deps.Log.Info("Claude process exited", "chat", s.key, "code", exit.Code, "signal", exit.Signal, "expected", s.isClosed(), "error", exit.Err, "stderr", diagnosticStderr(exit.Stderr))
		r.pool.Retire(s.key, s)
	}()
	return s, nil
}

func (r *runner) startSession(ctx context.Context, req agent.TurnRequest, newID string, servers []agent.MCPServer, own bool, instructions string, sources []string) (*liveSession, error) {
	id := req.SessionID
	if id == "" {
		id = newID
	}
	s := newLiveSession(id, req.Cwd)
	s.limits = r.limits
	s.key = agent.ChatID(agent.KindClaude, id)
	s.log = r.deps.Log.With("chat", s.key)
	s.ownTurn = func() {
		r.deps.Log.Info("Claude started a turn by itself", "chat", s.key)
		r.adopt(s.key, s.cwd)
	}
	if own {
		entry, release := r.deps.Tools.Attach(s, req, "")
		s.release = release
		servers = append(slices.Clone(servers), entry)
	}
	configured := map[string]claudecode.MCPServer{}
	for _, server := range servers {
		headers := map[string]string{}
		for _, h := range server.Headers {
			headers[h.Name] = h.Value
		}
		configured[server.Name] = claudecode.MCPServer{Type: server.Type, URL: server.URL, Headers: headers}
	}
	env := append(r.environment(), r.deps.ProjectEnvFor(req.Cwd)...)
	options := claudecode.Options{Executable: r.executable(), Cwd: req.Cwd, Env: env,
		SettingSources: sources, AllowBypass: os.Geteuid() != 0 || os.Getenv("IS_SANDBOX") != "", MCPServers: configured,
		AppendSystemPrompt: instructions}
	s.allowBypass = options.AllowBypass
	if req.SessionID == "" {
		options.SessionID = id
	} else {
		options.ResumeID = id
	}
	client, err := claudecode.Start(r.deps.Context, options, claudecode.Handlers{CanUseTool: s.respond, Elicitation: s.elicitation, PromptContext: s.promptContext})
	if err != nil {
		if s.release != nil {
			s.release()
		}
		return nil, err
	}
	s.client = client
	go s.consume()
	startup, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	s.catalog, err = client.Initialize(startup)
	if err != nil {
		s.close()
		return nil, fmt.Errorf("initialize Claude: %w", err)
	}
	return s, nil
}

func (r *runner) environment() []string {
	env := append(agent.ChildEnv(), r.deps.Env...)
	// Claude reports running and idle only when asked: running is how the host
	// sees a turn Claude starts by itself, and idle settles a joined one.
	env = append(env, "CLAUDE_CODE_EMIT_SESSION_STATE_EVENTS=1")
	// Claude drops an MCP call after 60 s by default, and a plugin's question
	// waits 10 minutes for the user (repogomcp's approveWait): give it longer,
	// so the host answers first and says why.
	if os.Getenv("MCP_TOOL_TIMEOUT") == "" {
		env = append(env, "MCP_TOOL_TIMEOUT=660000") // 11 minutes
	}
	// An explicit config directory changes account discovery even at the default path.
	if r.deps.Root != "" {
		env = append(env, "CLAUDE_CONFIG_DIR="+r.home)
	}
	return env
}

func (s *liveSession) applyConfig(ctx context.Context, cfg agent.TurnConfig) error {
	// An unset model is Claude's default. A live session keeps the last model
	// it was set to, so one moved off the default is moved back: the app sends
	// no model when the user picks the default.
	s.mu.Lock()
	want, pinned := cfg.Model, s.modelPinned
	s.mu.Unlock()
	if want == "" && pinned && !cfg.KeepModel {
		want = "default"
	}
	if want != "" {
		if err := s.client.SetModel(ctx, want); err != nil {
			if !rejectedConfig(err) {
				return err
			}
		} else {
			s.mu.Lock()
			s.lastModel, s.modelPinned = cfg.Model, cfg.Model != ""
			s.mu.Unlock()
		}
	}
	model, _ := s.selectedModel()
	settings := map[string]any{"fastMode": cfg.FastMode}
	if cfg.ReasoningLevel != "" && (model == nil || model.SupportsEffort && slices.Contains(model.Efforts, cfg.ReasoningLevel)) {
		settings["effortLevel"] = cfg.ReasoningLevel
	}
	if err := s.client.ApplyFlagSettings(ctx, settings); err != nil {
		if !rejectedConfig(err) {
			return err
		}
	}
	mode := map[agent.PermissionMode]string{agent.PermissionApprovalRequired: "default", agent.PermissionAutoAcceptEdits: "acceptEdits", agent.PermissionFullAccess: "bypassPermissions"}[cfg.PermissionMode]
	if cfg.Mode == "plan" {
		mode = "plan"
	}
	if mode != "" {
		if err := s.client.SetPermissionMode(ctx, mode); err != nil {
			if !rejectedConfig(err) {
				return err
			}
			return nil
		}
		s.mu.Lock()
		if mode == "plan" && s.mode != "plan" {
			s.prePlanMode = s.mode
		}
		s.mode = mode
		s.mu.Unlock()
	}
	return nil
}

// selectedModel is the session's model as Claude's catalog lists it, and the
// one it runs: the default resolved to its model, an alias to its id.
func (s *liveSession) selectedModel() (*claudecode.Model, string) {
	s.mu.Lock()
	selected := s.lastModel
	s.mu.Unlock()
	if selected == "" {
		selected = "default"
	}
	for i := range s.catalog.Models {
		m := &s.catalog.Models[i]
		if m.Value == selected || m.ResolvedModel == selected {
			return m, cmp.Or(m.ResolvedModel, m.Value)
		}
	}
	if selected == "default" {
		return nil, ""
	}
	return nil, selected
}

func rejectedConfig(err error) bool {
	var rejected *claudecode.ControlError
	return errors.As(err, &rejected)
}

func processError(exit claudecode.Exit) error {
	if exit.Err != nil {
		return fmt.Errorf("Claude exited (code %d, signal %s): %w", exit.Code, exit.Signal, exit.Err)
	}
	return fmt.Errorf("Claude exited before completing the turn (code %d)", exit.Code)
}

func resultError(m claudecode.Message) error {
	if !m.IsError {
		return nil
	}
	detail := strings.Join(m.Errors, "; ")
	if detail == "" {
		detail = m.Result
	}
	if detail == "" {
		detail = m.Subtype
	}
	return fmt.Errorf("Claude: %s", detail)
}
