// Package acp runs agents the host ships that speak the Agent Client
// Protocol over stdio, such as Antigravity, each through a Config of its own.
// The host keeps each chat's transcript itself, so history never depends on
// what the agent remembers.
package acp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/google/uuid"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/syscmd"
)

// Config is one kind of agent this runner serves: what differs between the
// agents the host ships.
type Config struct {
	Kind agent.Kind
	Name string
	// Home is its folder in the host's state: its chat transcripts.
	Home string
	// Find is how a chat in cwd starts the agent.
	Find func(cwd string) (Launch, error)

	// Settings is what a turn sets before its prompt, by session option
	// category (mode, thought_level): RepoGo's config in the agent's words,
	// most wanted first. The first value the option offers is set; none
	// leaves it alone.
	Settings func(agent.TurnConfig) map[string][]string
	// Mode is the session mode a turn runs in, by the agent's id for it, for
	// an agent that switches modes with session/set_mode rather than an
	// option. "" leaves it alone, and so does a mode the session's list
	// leaves out; a session that lists none takes any (grok lists none).
	Mode func(agent.TurnConfig) string
	// Allows reports a tool call a turn runs without asking, by the agent's
	// name for the tool.
	Allows func(cfg agent.TurnConfig, tool string) bool
	// OwnTools hands sessions RepoGo's own MCP server and RepoGo's
	// instructions, as Claude and Codex get them; SessionMeta is how the
	// agent takes the instructions, as session/new's _meta.
	OwnTools    bool
	SessionMeta func(instructions string) any
	// Steers is set for an agent that takes a prompt sent during a turn into
	// that turn.
	Steers bool
	// MCPOverHTTP is set for an agent that takes HTTP MCP servers though its
	// initialize doesn't say so.
	MCPOverHTTP bool
	// Tool reads a call recorded under the agent's own name for its tool. A
	// result row holds no input; false is a row that says nothing its call's
	// row didn't. Set, calls are recorded under the tool's name; unset, under
	// the title the agent gave each call.
	Tool func(call agent.ToolCall) (Tool, bool)
	// ToolName reads the agent's name for a call's tool from an update's
	// _meta and the call's input, for an agent that names it there rather
	// than in a name field; "" leaves the name as it was.
	ToolName func(meta, input json.RawMessage) string
	// Output completes a finished call's result from the agent's own record
	// of the session, for an agent whose ACP results leave some out: given
	// the call by its tool's name and input and the text ACP sent, it answers
	// the text to keep, and false while the record hasn't the result yet
	// (asked again for a moment, then the text ACP sent is kept).
	Output func(session, tool string, input json.RawMessage, sent string) (string, bool)
	// Shows reports whether the apps draw a row for a call. Set, a thought
	// with no such call beside it, before the next text, is kept as an
	// agent.EventThought, for an agent that thinks before every reply (grok),
	// whose thoughts would each be a row of their own; nil keeps every
	// thought as reasoning.
	Shows func(call agent.ToolCall) bool
	// Usage reads a prompt's tokens from its result's _meta, for an agent that
	// counts them there and not in the result's usage; agentMeta is
	// initialize's _meta. Its context replaces the turn's last one, and the
	// rest is added up.
	Usage func(agentMeta, result json.RawMessage) agent.Usage
	// Adopt finds a chat the agent started outside RepoGo (in a terminal), by
	// the agent's own session id: the folder it ran in. A turn sent to one
	// makes it RepoGo's, reopening the agent's session.
	Adopt func(session string) (cwd string, ok bool)
	// Past is the turns of a chat the agent started outside RepoGo, from the
	// agent's own record, which has them all; its file here doesn't.
	Past func(session string) ([]agent.Event, error)
	// Process picks the process a chat's turns run on from the agent's
	// session id, for an agent that keeps sessions in more than one place.
	// Nil runs every chat on the launch Find gives.
	Process func(m Launch, session string) Launch
	// Trust runs before each turn, once the chat has its id: an error stops
	// the turn before the agent starts in the folder. Nil runs every turn.
	Trust func(ctx context.Context, cwd, chatID string, io agent.TurnIO) error
	// CallAuth is the auth method Call signs in with before an agent's own
	// method, for an agent that answers some only once signed in (grok's
	// billing, right after it starts), when initialize offers it (grok's
	// unified build doesn't); "" calls straight away.
	CallAuth string
}

// Provider is this host's ACP runner and the transcripts it writes.
type Provider struct {
	deps agent.Dependencies
	cfg  Config
	// pool is each agent's process by its launch's Key; starting holds one
	// start per Key at a time, since a second instance would refuse to run.
	pool     agent.SessionPool[*agentProcess]
	starting sync.Map
	// live is the process each running turn is on, by chat key, for a steer.
	live     sync.Map
	sessions *Sessions
}

// NewWith builds a runner for one kind of agent.
func NewWith(deps agent.Dependencies, cfg Config) *Provider {
	dir := filepath.Join(deps.Root, cfg.Home)
	if deps.Root == "" {
		dir, _ = apphome.Path(cfg.Home)
	}
	return &Provider{
		deps:     deps,
		cfg:      cfg,
		sessions: newSessions(filepath.Join(dir, "chats"), cfg.Kind),
	}
}

func (p *Provider) Kind() agent.Kind { return p.cfg.Kind }
func (p *Provider) Name() string     { return p.cfg.Name }

// Available is true wherever the host runs: each project brings its own
// agents, and one that can't start says why in its turn.
func (p *Provider) Available() error {
	if p.deps.Context == nil || p.deps.Log == nil {
		return errors.New("ACP runner requires host context and logger")
	}
	return nil
}

// Sessions reads the transcripts of this host's ACP chats.
func (p *Provider) Sessions() session.Provider { return p.sessions }

// Chats is the same transcripts, for a shipped agent's own history reader.
func (p *Provider) Chats() *Sessions { return p.sessions }

func (p *Provider) Close() { p.pool.Close() }

// chat is the one a turn runs in: its id, agent and transcript.
type chat struct {
	id     string
	launch Launch
	file   *transcript
	// session is the agent's own id from an earlier process, if any.
	session string
	kind    agent.Kind
	// cwd is the folder Find took for the launch.
	cwd string
}

func (c chat) key() string { return agent.ChatID(c.kind, c.id) }

// Send runs one turn on the chat's agent process, starting one if needed.
func (p *Provider) Send(ctx context.Context, req agent.TurnRequest, io agent.TurnIO) (agent.Result, error) {
	c, err := p.open(req, io)
	if err != nil {
		return agent.Result{}, err
	}
	if err := c.file.event(agent.Event{Kind: agent.EventTurnStarted, TurnID: io.TurnID}); err != nil {
		return agent.Result{}, err
	}
	if err := c.file.event(agent.Event{Kind: agent.EventUserMessage, TurnID: io.TurnID, Text: req.Prompt}); err != nil {
		return agent.Result{}, err
	}
	// Asked once the turn is in the chat's file, so a no ends it there as a
	// failed turn with its reason, which the phone shows.
	var result agent.Result
	if p.cfg.Trust != nil {
		err = p.cfg.Trust(ctx, c.launch.Project, c.id, io)
		if err == nil {
			// Trust given just now may change the process the chat runs on.
			c.launch, err = p.launch(c.cwd, c.session)
		}
	}
	if err == nil {
		result, err = p.run(ctx, c, req, io)
	}
	result.SessionID = c.id
	end := agent.Event{Kind: agent.EventTurnFinished, TurnID: io.TurnID, Usage: result.Usage}
	if err != nil {
		end = agent.Event{Kind: agent.EventTurnFailed, TurnID: io.TurnID, Error: err.Error()}
	}
	if werr := c.file.event(end); werr != nil && err == nil {
		err = werr
	}
	return result, err
}

func (p *Provider) run(ctx context.Context, c chat, req agent.TurnRequest, io agent.TurnIO) (agent.Result, error) {
	proc, err := p.acquire(ctx, c.launch, io)
	if err != nil {
		return agent.Result{}, err
	}
	defer p.pool.Release(proc.key, proc)
	p.live.Store(c.key(), proc)
	defer p.live.Delete(c.key())
	result, err := p.turn(ctx, proc, c, req, io)
	if err != nil {
		var f failure
		if errors.As(err, &f) {
			p.deps.Log.Info("ACP agent failed", "agent", c.launch.ID, "step", f.step, "error", detail(err, proc.client))
		}
		if proc.exited() {
			p.pool.Retire(proc.key, proc)
		}
	}
	return result, err
}

// turn opens the chat's session in the process, on the model asked for, and
// runs the prompt.
func (p *Provider) turn(ctx context.Context, proc *agentProcess, c chat, req agent.TurnRequest, io agent.TurnIO) (agent.Result, error) {
	cs, err := proc.session(ctx, c, p.servers(ctx, c, proc, req), p.meta(req))
	if err != nil {
		return agent.Result{}, err
	}
	if err := proc.useModel(ctx, cs, req.Config.Model, req.Config.KeepModel); err != nil {
		return agent.Result{}, err
	}
	if p.cfg.Settings != nil {
		if err := proc.useSettings(ctx, cs, p.cfg.Settings(req.Config)); err != nil {
			return agent.Result{}, err
		}
	}
	if p.cfg.Mode != nil {
		if err := proc.useMode(ctx, cs, p.cfg.Mode(req.Config)); err != nil {
			return agent.Result{}, err
		}
	}
	id, name := proc.modelInUse(cs)
	_ = c.file.append(line{Type: lineModel, Model: id, ModelName: name, Settings: session.SettingsOf(req.Config)})
	if id != "" {
		if err := io.ReportSession(c.id, id); err != nil {
			return agent.Result{}, err
		}
	}
	req.SelectHandoff(p.deps.Tools, cs.hasTools)
	return proc.prompt(ctx, cs, req, io, func(tool string) bool {
		return p.cfg.Allows != nil && p.cfg.Allows(req.Config, tool)
	}, p.cfg)
}

// Steer sends req into its chat's running turn, for an agent that takes one.
func (p *Provider) Steer(_ context.Context, turnID, id string, req agent.TurnRequest) error {
	if !p.cfg.Steers {
		return fmt.Errorf("%s takes no message during a turn", p.cfg.Name)
	}
	v, ok := p.live.Load(req.ChatID)
	if !ok {
		return errors.New("no turn to steer")
	}
	return v.(*agentProcess).steer(req.ChatID, turnID, id, req)
}

// open finds the chat a turn belongs to. A new one gets its id and file here,
// before anything runs, so the phone can follow the turn and its questions.
func (p *Provider) open(req agent.TurnRequest, io agent.TurnIO) (chat, error) {
	if req.SessionID != "" {
		path := p.sessions.path(req.SessionID)
		info, err := readInfo(path)
		if errors.Is(err, os.ErrNotExist) && p.cfg.Adopt != nil {
			if cwd, ok := p.cfg.Adopt(req.SessionID); ok {
				info, err = p.adopt(req.SessionID, cwd)
			}
		}
		if err != nil {
			return chat{}, fmt.Errorf("open chat: %w", err)
		}
		m, err := p.launch(info.Cwd, info.Session)
		if err != nil {
			return chat{}, err
		}
		// Every turn names its chat: the phone's live view of a turn starts here.
		if err := io.ReportSession(req.SessionID, ""); err != nil {
			return chat{}, err
		}
		return chat{id: req.SessionID, launch: m, file: &transcript{path: path}, session: info.Session, kind: p.cfg.Kind, cwd: info.Cwd}, nil
	}
	m, err := p.launch(req.Cwd, "")
	if err != nil {
		return chat{}, err
	}
	id := uuid.NewString()
	file, err := createTranscript(p.sessions.path(id), m.ID, req.Cwd)
	if err != nil {
		return chat{}, err
	}
	if err := io.ReportSession(id, ""); err != nil {
		return chat{}, errors.Join(err, os.Remove(file.path))
	}
	return chat{id: id, launch: m, file: file, kind: p.cfg.Kind, cwd: req.Cwd}, nil
}

// launch is the agent a chat in cwd runs, on the process its session needs.
func (p *Provider) launch(cwd, session string) (Launch, error) {
	m, err := p.cfg.Find(cwd)
	if err != nil {
		return m, err
	}
	if p.cfg.Process != nil && session != "" {
		m = p.cfg.Process(m, session)
	}
	return m, nil
}

// adopt starts the host's file for a chat the agent began on its own, under
// the agent's id for it, so its next turn reopens that session.
func (p *Provider) adopt(session, cwd string) (chatInfo, error) {
	if _, err := p.sessions.Adopt(session, cwd); err != nil {
		return chatInfo{}, err
	}
	return readInfo(p.sessions.path(session))
}

// acquire returns the agent's running process, or starts one: it outlives
// the turn, so each chat's session keeps its context between messages.
func (p *Provider) acquire(ctx context.Context, m Launch, io agent.TurnIO) (*agentProcess, error) {
	key := m.Key()
	lock, _ := p.starting.LoadOrStore(key, &sync.Mutex{})
	lock.(*sync.Mutex).Lock()
	defer lock.(*sync.Mutex).Unlock()
	epoch := p.pool.Epoch()
	if proc, ok := p.pool.Get(key); ok {
		if !proc.exited() && proc.fingerprint == m.Fingerprint {
			return proc, nil
		}
		p.pool.Release(key, proc)
		p.pool.Retire(key, proc)
	}
	proc, err := p.start(ctx, m)
	if err != nil {
		return nil, err
	}
	if !p.pool.Put(epoch, proc.key, proc, proc.reapable, proc.close) {
		proc.close()
		return nil, fmt.Errorf("%s closed during startup", m.Name)
	}
	go func() {
		<-proc.client.Done()
		exit := proc.client.Exit()
		p.deps.Log.Info("ACP agent exited", "agent", m.ID, "dir", m.Dir, "code", exit.Code,
			"signal", exit.Signal, "expected", proc.isClosed(), "error", exit.Err, "stderr", syscmd.LastLine(exit.Stderr))
		p.pool.Retire(proc.key, proc)
	}()
	return proc, nil
}
