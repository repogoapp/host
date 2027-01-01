package codex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/codexappserver"
	"github.com/repogoapp/host/internal/syscmd"
)

// A resumed thread replays its rollout before answering, so opening one may
// take longer than a fresh start.
const openTimeout = 60 * time.Second

// errOpenElsewhere is a resume refused because another Codex app is writing
// the thread; Codex lets one process write a thread at a time.
var errOpenElsewhere = errors.New("This chat is open in Codex on your environment. Close it there, then send again.")

type runner struct {
	deps       agent.Dependencies
	pool       agent.SessionPool[*liveSession]
	executable func() string
	home       string
	// background is Codex's shared app server; nil on a test host.
	background *background
	tokens     *toolTokens
	owned      ownedTurns
	// trust is each folder's answer kept until restart; a saved Trust is
	// config.toml's.
	trust agent.TrustAnswers
}

func (r *runner) Kind() agent.Kind { return agent.KindCodex }
func (r *runner) Available() error {
	if r.deps.Context == nil || r.deps.Log == nil {
		return errors.New("Codex runner requires host context and logger")
	}
	if _, err := exec.LookPath(r.executable()); err != nil {
		return errors.New("Codex CLI not installed")
	}
	return nil
}
func (r *runner) Close() { r.pool.Close() }

// Send runs one turn on the chat's live app server, starting one if needed.
// The process outlives the turn, so the thread stays loaded and the
// provider's prompt cache survives.
func (r *runner) Send(ctx context.Context, req agent.TurnRequest, io agent.TurnIO) (agent.Result, error) {
	s, err := r.acquireSession(ctx, req)
	if errors.Is(err, errOpenElsewhere) && !io.RequireLocal {
		return r.queue(ctx, req)
	}
	if err != nil {
		return agent.Result{}, err
	}
	if err := io.ReportSession(s.id, ""); err != nil {
		if req.SessionID == "" {
			r.pool.Retire(s.key, s)
		} else {
			r.pool.Release(s.key, s)
		}
		return agent.Result{}, err
	}
	if r.trustFolder(ctx, req, io, s.id) {
		// Codex reads a folder's config as a thread opens. A thread with a
		// rollout reopens now; a new one has none until its first turn, so
		// it reopens on the next.
		if req.SessionID == "" {
			s.mu.Lock()
			s.fingerprint = ""
			s.mu.Unlock()
		} else {
			r.pool.Retire(s.key, s)
			if s, err = r.acquireSession(ctx, req); err != nil {
				return agent.Result{}, err
			}
		}
	}
	defer r.pool.Release(s.key, s)
	req.SelectHandoff(r.deps.Tools, s.release != nil)
	result, err := s.send(ctx, req, io)
	if err != nil {
		r.pool.Retire(s.key, s)
		// A new sign-in the shared server hasn't taken: fix it now, so the
		// next send works.
		if s.shared && r.background != nil && isAuthError(err) {
			r.background.repairAuth(context.WithoutCancel(ctx), true)
		}
	}
	return result, err
}

// Steer adds req to the chat's running turn, which reads it before its next
// model request. An error means Codex did not take it.
func (r *runner) Steer(ctx context.Context, turnID, id string, req agent.TurnRequest) error {
	s, ok := r.pool.Get(req.ChatID)
	if !ok {
		return errors.New("no Codex session for the chat")
	}
	defer r.pool.Release(req.ChatID, s)
	return s.steer(ctx, turnID, id, req)
}

// Unsteer takes back a message Codex hasn't been given yet.
func (r *runner) Unsteer(_ context.Context, chatID, id string) bool {
	s, ok := r.pool.Get(chatID)
	if !ok {
		return false
	}
	defer r.pool.Release(chatID, s)
	return s.unsteer(id)
}

// acquireSession returns the chat's live session, or opens one when there is
// none, it is for another working tree or thread, or its MCP servers changed:
// a thread keeps the servers it opened with.
func (r *runner) acquireSession(ctx context.Context, req agent.TurnRequest) (*liveSession, error) {
	epoch := r.pool.Epoch()
	o := r.opening(ctx, req)
	if s, ok := r.pool.Get(req.ChatID); ok {
		s.mu.Lock()
		matches := s.cwd == req.Cwd && (req.SessionID == "" || req.SessionID == s.id)
		same := matches && s.fingerprint == o.fingerprint && !s.closed
		// A chat on its own app server moves to the background server once
		// that runs, so the terminal can open the thread too.
		if same && !s.shared && r.background != nil && r.background.running() {
			same = false
		}
		busy := s.busyLocked()
		s.mu.Unlock()
		if same {
			select {
			case <-s.client.Done():
			default:
				return s, nil
			}
		}
		if busy {
			r.pool.Release(req.ChatID, s)
			return nil, errors.New("Codex session configuration changed while it is still answering; stop or wait for it to finish")
		}
		if matches && req.SessionID == "" {
			req.SessionID = s.id
		}
		r.pool.Retire(req.ChatID, s)
	}
	return r.openSession(ctx, epoch, req, o, nil)
}

// Fork copies the thread into a new one, which stays open for its first
// message with the tools and instructions a new chat's thread gets.
func (r *runner) Fork(ctx context.Context, req agent.ForkRequest) (string, error) {
	turn := agent.TurnRequest{SessionID: req.SessionID, Cwd: req.Cwd, Device: req.Device}
	s, err := r.openSession(ctx, r.pool.Epoch(), turn, r.opening(ctx, turn), &req)
	if err != nil {
		return "", err
	}
	r.pool.Release(s.key, s)
	return s.id, nil
}

// opening is what a thread opens with besides its turn's settings; the
// fingerprint changes when any of it does.
type opening struct {
	servers      []agent.MCPServer
	own          bool
	instructions string
	fingerprint  string
}

func (r *runner) opening(ctx context.Context, req agent.TurnRequest) opening {
	var o opening
	if r.deps.MCP != nil {
		o.servers = r.deps.MCP(ctx, req.Cwd)
	}
	o.own = r.deps.Tools != nil && r.deps.Tools.On(req.Cwd)
	if r.deps.Instructions != nil {
		o.instructions = r.deps.Instructions(req)
	}
	raw, _ := json.Marshal(struct {
		Servers      []agent.MCPServer
		Own          bool
		Instructions string
	}{o.servers, o.own, o.instructions})
	sum := sha256.Sum256(raw)
	o.fingerprint = hex.EncodeToString(sum[:])
	return o
}

// openSession starts a session and pools it, leased to the caller.
func (r *runner) openSession(ctx context.Context, epoch uint64, req agent.TurnRequest, o opening, fork *agent.ForkRequest) (*liveSession, error) {
	s, err := r.startSession(ctx, req, o, fork)
	if err != nil {
		return nil, err
	}
	s.fingerprint = o.fingerprint
	if !r.pool.Put(epoch, s.key, s, s.reapable, s.close) {
		s.close()
		return nil, errors.New("Codex session closed during startup")
	}
	go func() {
		<-s.client.Done()
		exit := s.client.Exit()
		if s.shared {
			r.deps.Log.Info("Codex background server connection closed", "chat", s.key, "expected", s.isClosed(), "error", exit.Err)
			r.pool.Retire(s.key, s)
			return
		}
		r.deps.Log.Info("Codex process exited", "chat", s.key, "code", exit.Code, "signal", exit.Signal, "expected", s.isClosed(), "error", exit.Err, "stderr", syscmd.LastLine(exit.Stderr))
		r.pool.Retire(s.key, s)
	}()
	return s, nil
}

// startSession joins Codex's background server, or starts an app server of
// the chat's own, and opens the thread the chat names, a fork of it, or a new
// one. A resume that fails is the turn's error: a fresh thread would answer in
// a different conversation than the one on the user's screen.
func (r *runner) startSession(ctx context.Context, req agent.TurnRequest, o opening, fork *agent.ForkRequest) (*liveSession, error) {
	servers := o.servers
	resume := req.SessionID != "" && fork == nil
	s := newLiveSession(req.Cwd)
	s.owned = &r.owned
	handlers := codexappserver.Handlers{Request: s.respond}
	if r.background != nil {
		s.client, s.shared = r.background.dial(r.deps.Context, handlers)
	}
	// On the background server the server itself holds the writer lock, so
	// only a resume it refuses says another app has the thread.
	if !s.shared && resume && threadOpenElsewhere(r.home, req.SessionID) {
		return nil, errOpenElsewhere
	}
	projectEnv := r.deps.ProjectEnvFor(req.Cwd)
	if o.own {
		// The shared server keeps a thread's entry while it holds the thread,
		// so a thread it may hold answers to the token it opened with.
		var token string
		if s.shared && resume {
			token = r.tokens.get(req.SessionID)
		}
		entry, release := r.deps.Tools.Attach(s, req, token)
		s.release, s.toolToken = release, bearer(entry)
		servers = append(slices.Clone(servers), entry)
	}
	if !s.shared {
		client, err := codexappserver.Start(r.deps.Context, codexappserver.Options{
			Executable: r.executable(), Cwd: req.Cwd, Env: append(r.environment(), projectEnv...),
		}, handlers)
		if err != nil {
			if s.release != nil {
				s.release()
			}
			return nil, err
		}
		s.client = client
	}
	client := s.client
	go s.consume()
	open, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	if err := client.Initialize(open); err != nil {
		s.close()
		return nil, fmt.Errorf("initialize Codex: %w", withStderr(err, client))
	}
	params := threadParams(req, servers, o.instructions)
	if s.shared {
		if env := shellEnv(projectEnv); env != nil {
			if params.Config == nil {
				params.Config = map[string]any{}
			}
			params.Config["shell_environment_policy"] = env
		}
	}
	var thread codexappserver.ThreadResponse
	var err error
	params.ThreadID = req.SessionID
	switch {
	case fork != nil:
		params.LastTurnID = fork.AfterTurn
		thread, err = client.ThreadFork(open, params)
	case resume:
		thread, err = client.ThreadResume(open, params)
	default:
		thread, err = client.ThreadStart(open, params)
	}
	if err != nil {
		s.close()
		if fork != nil {
			return nil, fmt.Errorf("fork Codex chat: %w", withStderr(err, client))
		}
		if resume && strings.Contains(err.Error(), "already has an active writer") {
			return nil, errOpenElsewhere
		}
		if resume {
			return nil, fmt.Errorf("reopen Codex chat: %w", withStderr(err, client))
		}
		return nil, fmt.Errorf("start Codex chat: %w", withStderr(err, client))
	}
	if resume && thread.Thread.ID != req.SessionID {
		s.close()
		return nil, fmt.Errorf("reopen Codex chat: Codex opened %s instead of %s", thread.Thread.ID, req.SessionID)
	}
	s.id = thread.Thread.ID
	s.key = agent.ChatID(agent.KindCodex, s.id)
	if s.shared {
		r.tokens.put(s.id, s.toolToken)
	}
	s.model = thread.Model
	if thread.ReasoningEffort != nil {
		s.effort = *thread.ReasoningEffort
	}
	return s, nil
}

// environment is the host's, plus what hooks read to know a device sent the
// turn. A test Root isolates Codex's home; otherwise the user's own is found.
func (r *runner) environment() []string {
	env := append(agent.ChildEnv(), r.deps.Env...)
	if r.deps.Root != "" {
		env = append(env, "CODEX_HOME="+r.home)
	}
	return env
}

// threadParams open a new thread on the chat's model and effort, the ones its
// first turn sends: Codex would otherwise start on its defaults and switch
// once the turn arrives. A resumed one keeps its own until the turn: Codex
// writes different ones to its file at once, and a switch back to the thread
// resumes it only if the file is as the chat left it.
func threadParams(req agent.TurnRequest, servers []agent.MCPServer, instructions string) codexappserver.ThreadParams {
	config := mcpConfig(servers)
	if req.SessionID != "" {
		req.Config.Model, req.Config.ReasoningLevel = "", ""
	}
	if effort := req.Config.ReasoningLevel; effort != "" {
		if config == nil {
			config = map[string]any{}
		}
		config["model_reasoning_effort"] = effort
	}
	return codexappserver.ThreadParams{Cwd: req.Cwd, Model: req.Config.Model, Config: config, DeveloperInstructions: instructions}
}

// mcpConfig is the servers as config.toml's mcp_servers table, layered over
// the user's own servers rather than replacing them.
func mcpConfig(servers []agent.MCPServer) map[string]any {
	if len(servers) == 0 {
		return nil
	}
	table := map[string]any{}
	for _, server := range servers {
		headers := map[string]string{}
		for _, h := range server.Headers {
			headers[h.Name] = h.Value
		}
		table[server.Name] = map[string]any{"url": server.URL, "http_headers": headers}
	}
	return map[string]any{"mcp_servers": table}
}

func withStderr(err error, c *codexappserver.Client) error {
	if line := syscmd.LastLine(c.Stderr()); line != "" {
		return fmt.Errorf("%w (%s)", err, line)
	}
	return err
}
