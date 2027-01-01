package acp

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/release"
	"github.com/repogoapp/host/internal/stdiorpc"
)

// Starting an agent can install it first (npx) or boot a dev server (eve).
const openTimeout = 2 * time.Minute

// cancelGrace is how long a stopped turn waits for the agent to confirm
// before its process is ended instead.
const cancelGrace = 10 * time.Second

// historyLimit caps the earlier conversation handed to an agent that can't
// reopen its own session, from the newest end.
const historyLimit = 24 << 10

// toolOutputLimit caps a tool result kept in the transcript.
const toolOutputLimit = 64 << 10

// agentProcess is one running agent, shared by every chat that runs it: an
// ACP agent serves many sessions, and some (eve) allow one instance per folder.
type agentProcess struct {
	key         string
	fingerprint string
	name        string
	workdir     string
	client      *stdiorpc.Client
	caps        agentCapabilities
	// auth is the sign-in methods initialize offered.
	auth []string
	// meta is initialize's _meta, for Config.Usage.
	meta json.RawMessage

	mu sync.Mutex
	// chats is each chat's session by chat key; bySession the same sessions
	// by the agent's id, which its updates and requests name.
	chats     map[string]*chatSession
	bySession map[string]*chatSession
	closed    bool
	lastUsed  time.Time
}

// chatSession is one chat's session in its agent's process.
type chatSession struct {
	id   string
	key  string
	proc *agentProcess
	file *transcript
	turn *turnState
	// release ends RepoGo's tools for the session, when it was given them.
	release  func()
	hasTools bool
	// loading is set while session/load replays history the file already has.
	loading bool
	// replay hands the chat so far to the first prompt of a session that
	// could not be reopened.
	replay bool
	// models is the session's model option as the agent last reported it,
	// options all of its options.
	models  agentModels
	options []configOption
	// started is the model the session ran before RepoGo first switched it,
	// the agent's default: a turn that names no model goes back to it.
	started string
	// modes is the session's modes as the agent last reported them.
	modes sessionModes
}

// start runs the agent and agrees on the protocol; sessions open per chat.
func (p *Provider) start(ctx context.Context, m Launch) (*agentProcess, error) {
	proc := &agentProcess{
		key: m.Key(), fingerprint: m.Fingerprint, name: m.Name, workdir: m.Project,
		chats: map[string]*chatSession{}, bySession: map[string]*chatSession{}, lastUsed: time.Now(),
	}
	env := append(agent.ChildEnv(), p.deps.Env...)
	client, err := stdiorpc.Start(p.deps.Context, stdiorpc.Options{
		Executable: m.Command, Args: m.Args, Cwd: m.Project, Env: env, Version: "2.0", LogLines: true,
	}, stdiorpc.Handlers{Request: proc.request, Notification: proc.notify})
	if err != nil {
		p.deps.Log.Info("ACP agent failed", "agent", m.ID, "step", "start", "error", err)
		return nil, failure{name: m.Name, step: "couldn't start", err: err}
	}
	proc.client = client
	open, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	var init initializeResult
	err = client.Call(open, methodInitialize, initializeParams{
		ProtocolVersion: protocolVersion, ClientInfo: implementation{Name: "repogo", Version: release.Version},
	}, &init)
	if err != nil {
		p.deps.Log.Info("ACP agent failed", "agent", m.ID, "step", "initialize", "error", detail(err, client))
		proc.close()
		return nil, failure{name: m.Name, step: "couldn't start", err: err}
	}
	proc.caps, proc.meta = init.AgentCapabilities, init.Meta
	for _, m := range init.AuthMethods {
		proc.auth = append(proc.auth, m.ID)
	}
	return proc, nil
}

// session is the chat's session in this process, opening one when it has
// none: the chat's own again when the agent can load it, else a new one that
// is told the conversation so far. servers is the MCP servers a session
// opens with, and meta what session/new adds as _meta.
func (proc *agentProcess) session(ctx context.Context, c chat, servers func(*chatSession) []mcpServer, meta any) (*chatSession, error) {
	proc.mu.Lock()
	cs := proc.chats[c.key()]
	proc.mu.Unlock()
	if cs != nil {
		return cs, nil
	}
	open, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	cs = &chatSession{key: c.key(), proc: proc, file: c.file}
	params := sessionParams{Cwd: proc.workdir, MCPServers: servers(cs), Meta: meta}
	if c.session != "" && proc.caps.LoadSession {
		cs.id, cs.loading = c.session, true
		proc.register(c, cs)
		params.SessionID = c.session
		var loaded sessionResult
		err := proc.client.Call(open, methodLoad, params, &loaded)
		proc.mu.Lock()
		cs.loading = false
		proc.mu.Unlock()
		if err == nil {
			proc.setOptions(cs, loaded.ConfigOptions)
			proc.setModes(cs, loaded.Modes)
			return cs, nil
		}
		proc.unregister(c, cs)
		params.SessionID = ""
	}
	var opened newSessionResult
	if err := proc.client.Call(open, methodNewSession, params, &opened); err != nil {
		cs.end()
		return nil, failure{name: proc.name, step: "couldn't open a chat", err: err}
	}
	cs.id, cs.replay = opened.SessionID, c.session != "" || c.hasHistory()
	if err := c.file.append(line{Type: lineSession, Session: cs.id}); err != nil {
		cs.end()
		return nil, err
	}
	proc.register(c, cs)
	proc.setOptions(cs, opened.ConfigOptions)
	proc.setModes(cs, opened.Modes)
	return cs, nil
}

// setModes takes the modes a session reported; nil keeps what it had.
func (proc *agentProcess) setModes(cs *chatSession, modes *sessionModes) {
	if modes == nil {
		return
	}
	proc.mu.Lock()
	cs.modes = *modes
	proc.mu.Unlock()
}

// useMode moves the session to the mode a turn asks for, when it offers that
// mode and isn't in it.
func (proc *agentProcess) useMode(ctx context.Context, cs *chatSession, mode string) error {
	proc.mu.Lock()
	modes := cs.modes
	proc.mu.Unlock()
	offered := len(modes.AvailableModes) == 0 ||
		slices.ContainsFunc(modes.AvailableModes, func(m sessionMode) bool { return m.ID == mode })
	if mode == "" || !offered || modes.CurrentModeID == mode {
		return nil
	}
	if err := proc.client.Call(ctx, methodSetMode, setModeParams{SessionID: cs.id, ModeID: mode}, nil); err != nil {
		return failure{name: proc.name, step: "couldn't switch to " + mode + " mode", err: err}
	}
	proc.mu.Lock()
	cs.modes.CurrentModeID = mode
	proc.mu.Unlock()
	return nil
}

// end releases what the session holds outside the agent: RepoGo's tools.
func (cs *chatSession) end() {
	if cs.release != nil {
		cs.release()
		cs.release = nil
	}
}

// Running is the turn the session is on, for RepoGo's tools.
func (cs *chatSession) Running() (agent.RunningTurn, bool) {
	cs.proc.mu.Lock()
	t := cs.turn
	cs.proc.mu.Unlock()
	if t == nil {
		return agent.RunningTurn{}, false
	}
	return agent.RunningTurn{Ctx: t.ctx, TurnID: t.io.TurnID, ChatID: cs.key, Cwd: cs.proc.workdir,
		Device: t.io.Device, Config: t.io.Config, Parent: t.io.Parent, App: t.io.App, Ask: t.io.Ask}, true
}

// setOptions takes a session's options as the agent reported them, keeping
// its model option for the picker.
func (proc *agentProcess) setOptions(cs *chatSession, options []configOption) {
	if len(options) == 0 {
		return
	}
	models, ok := modelOption(options)
	proc.mu.Lock()
	cs.options = options
	if ok {
		cs.models = models
	}
	proc.mu.Unlock()
}

// useModel switches a session to the model a turn asks for, when the agent
// offers it per session.
func (proc *agentProcess) useModel(ctx context.Context, cs *chatSession, model string, keep bool) error {
	proc.mu.Lock()
	current, started := cs.models, cs.started
	proc.mu.Unlock()
	if current.ConfigID == "" {
		return nil
	}
	// The app names no model when the user picks the default; an agent's
	// send that names none keeps the current one.
	if model == "" && !keep {
		model = started
	}
	if model == "" || model == current.Current {
		return nil
	}
	if !slices.ContainsFunc(current.Models, func(m Model) bool { return m.ID == model }) {
		return fmt.Errorf("%s doesn't offer %s", proc.name, model)
	}
	var set sessionResult
	err := proc.client.Call(ctx, methodSetConfig, setConfigParams{SessionID: cs.id, ConfigID: current.ConfigID, Value: model}, &set)
	if err != nil {
		return failure{name: proc.name, step: "couldn't switch to " + model, err: err}
	}
	proc.mu.Lock()
	if cs.started == "" {
		cs.started = current.Current
	}
	proc.mu.Unlock()
	proc.setOptions(cs, set.ConfigOptions)
	return nil
}

// useSettings sets the session's options a turn asks for, by category: the
// first value of each that the agent offers, unless it is already set.
func (proc *agentProcess) useSettings(ctx context.Context, cs *chatSession, want map[string][]string) error {
	for _, category := range slices.Sorted(maps.Keys(want)) {
		proc.mu.Lock()
		option, ok := optionIn(cs.options, category)
		proc.mu.Unlock()
		if !ok {
			continue
		}
		offered := choices(option.Options)
		i := slices.IndexFunc(want[category], func(v string) bool {
			return v != "" && slices.ContainsFunc(offered, func(m Model) bool { return m.ID == v })
		})
		if i < 0 || option.CurrentValue == want[category][i] {
			continue
		}
		value := want[category][i]
		var set sessionResult
		err := proc.client.Call(ctx, methodSetConfig, setConfigParams{SessionID: cs.id, ConfigID: option.ID, Value: value}, &set)
		if err != nil {
			return failure{name: proc.name, step: "couldn't set " + strings.ToLower(cmp.Or(option.Name, option.ID)), err: err}
		}
		proc.setOptions(cs, set.ConfigOptions)
	}
	return nil
}

// optionIn is the option of a category among a session's options, else the
// one with that id.
func optionIn(options []configOption, category string) (configOption, bool) {
	for _, o := range options {
		if o.Category == category {
			return o, true
		}
	}
	for _, o := range options {
		if o.ID == category {
			return o, true
		}
	}
	return configOption{}, false
}

// modelInUse is the model a session's next turn runs on and its display
// name: the session's own model option.
func (proc *agentProcess) modelInUse(cs *chatSession) (id, name string) {
	proc.mu.Lock()
	id, models := cs.models.Current, cs.models.Models
	proc.mu.Unlock()
	for _, model := range models {
		if model.ID == id {
			return id, model.Name
		}
	}
	return id, ""
}

// busy reports whether any chat's turn is running on this process.
func (proc *agentProcess) busy() bool {
	proc.mu.Lock()
	defer proc.mu.Unlock()
	for _, cs := range proc.chats {
		if cs.turn != nil {
			return true
		}
	}
	return false
}

func (proc *agentProcess) register(c chat, cs *chatSession) {
	proc.mu.Lock()
	defer proc.mu.Unlock()
	proc.chats[c.key()], proc.bySession[cs.id] = cs, cs
}

func (proc *agentProcess) unregister(c chat, cs *chatSession) {
	proc.mu.Lock()
	defer proc.mu.Unlock()
	delete(proc.chats, c.key())
	delete(proc.bySession, cs.id)
}

// servers is what a chat's sessions open with: the project's MCP servers,
// for an agent that takes HTTP ones, and RepoGo's own when the Config gives
// them. ACP requires the list, so it is empty rather than absent.
func (p *Provider) servers(ctx context.Context, c chat, proc *agentProcess, req agent.TurnRequest) func(*chatSession) []mcpServer {
	return func(cs *chatSession) []mcpServer {
		out := []mcpServer{}
		if !proc.caps.MCPCapabilities.HTTP && !p.cfg.MCPOverHTTP {
			return out
		}
		var list []agent.MCPServer
		if p.deps.MCP != nil {
			list = p.deps.MCP(ctx, c.launch.Project)
		}
		if p.cfg.OwnTools && p.deps.Tools != nil && p.deps.Tools.On(req.Cwd) {
			entry, release := p.deps.Tools.Attach(cs, req, "")
			cs.release = release
			cs.hasTools = true
			list = append(list, entry)
		}
		for _, server := range list {
			headers := []header{}
			for _, h := range server.Headers {
				headers = append(headers, header{Name: h.Name, Value: h.Value})
			}
			out = append(out, mcpServer{Type: "http", Name: server.Name, URL: server.URL, Headers: headers})
		}
		return out
	}
}

// meta is what a new session's _meta carries: RepoGo's instructions, for an
// agent whose Config says how it takes them.
func (p *Provider) meta(req agent.TurnRequest) any {
	if !p.cfg.OwnTools || p.cfg.SessionMeta == nil || p.deps.Instructions == nil {
		return nil
	}
	if text := p.deps.Instructions(req); text != "" {
		return p.cfg.SessionMeta(text)
	}
	return nil
}

// hasHistory reports whether the chat had turns before this one started.
func (c chat) hasHistory() bool {
	events, _ := readEvents(c.file.path)
	for _, e := range events {
		if e.Kind == agent.EventTurnFinished || e.Kind == agent.EventTurnFailed {
			return true
		}
	}
	return false
}

// prompt runs one turn in a chat's session. Stopping sends session/cancel and
// waits for the agent to confirm; one that doesn't is ended. A prompt steered
// into the turn takes it over: the turn ends when the newest one answers.
func (proc *agentProcess) prompt(ctx context.Context, cs *chatSession, req agent.TurnRequest, io agent.TurnIO, allows func(string) bool,
	cfg Config) (agent.Result, error) {
	proc.mu.Lock()
	replay := cs.replay
	proc.mu.Unlock()
	blocks, err := proc.blocks(cs, req, io.TurnID, replay)
	if err != nil {
		return agent.Result{}, err
	}
	t := &turnState{ctx: ctx, io: io, file: cs.file, workdir: proc.workdir, allows: allows,
		read: cfg.Tool, toolName: cfg.ToolName, shows: cfg.Shows, tools: map[string]*toolState{}}
	if output := cfg.Output; output != nil {
		session := cs.id
		t.output = func(tool string, input json.RawMessage, sent string) (string, bool) {
			return output(session, tool, input, sent)
		}
	}
	if usage := cfg.Usage; usage != nil {
		t.usageIn = func(result json.RawMessage) agent.Usage { return usage(proc.meta, result) }
	}
	proc.mu.Lock()
	if cs.turn != nil {
		proc.mu.Unlock()
		return agent.Result{}, errors.New("the agent is still answering")
	}
	cs.turn, cs.replay = t, false
	proc.mu.Unlock()
	defer func() {
		proc.mu.Lock()
		cs.turn, proc.lastUsed = nil, time.Now()
		proc.mu.Unlock()
	}()

	// The call outlives ctx: a stopped turn still waits for the agent's reply.
	call := context.WithoutCancel(ctx)
	wait := proc.send(call, cs.id, blocks)
	req.Handoff.Observe("session/prompt", "submitted")
	var got promptAnswer
	for {
		select {
		case got = <-wait:
			t.count(got.result)
		case <-ctx.Done():
			_ = proc.client.Notify(call, methodCancel, cancelParams{SessionID: cs.id})
			timer := time.NewTimer(cancelGrace)
			defer timer.Stop()
			for _, w := range append([]<-chan promptAnswer{wait}, t.seal()...) {
				select {
				case a := <-w:
					t.count(a.result)
				case <-timer.C:
					proc.close()
				}
			}
			t.finish()
			return t.result(stopCancelled), ctx.Err()
		}
		next := t.seal()
		if len(next) == 0 {
			break
		}
		// Every prompt steered in answers once the turn ends; the newest is
		// the one the turn ends with.
		for _, w := range next[:len(next)-1] {
			go func() { t.count((<-w).result) }()
		}
		wait = next[len(next)-1]
	}
	t.finish()
	if got.err != nil {
		return t.result(""), failure{name: proc.name, step: "couldn't answer", err: got.err}
	}
	return t.result(got.result.StopReason), nil
}

// promptAnswer is what a session/prompt call came back with.
type promptAnswer struct {
	result promptResult
	err    error
}

// send calls session/prompt; the answer arrives on the channel.
func (proc *agentProcess) send(ctx context.Context, session string, blocks []contentBlock) <-chan promptAnswer {
	done := make(chan promptAnswer, 1)
	go func() {
		var r promptResult
		err := proc.client.Call(ctx, methodPrompt, promptParams{SessionID: session, Prompt: blocks}, &r)
		done <- promptAnswer{r, err}
	}()
	return done
}

// steer sends req into the chat's running turn, which then lasts until its
// answer; an error means the turn had ended, or wasn't turnID. It is in the
// transcript from here, so it counts as read.
func (proc *agentProcess) steer(chatKey, turnID, id string, req agent.TurnRequest) error {
	proc.mu.Lock()
	cs := proc.chats[chatKey]
	var t *turnState
	if cs != nil {
		t = cs.turn
	}
	proc.mu.Unlock()
	if t == nil || t.io.TurnID != turnID {
		return errors.New("no turn to steer")
	}
	blocks, err := proc.blocks(cs, req, turnID, false)
	if err != nil {
		return err
	}
	err = t.steer(req.Prompt, func() <-chan promptAnswer {
		return proc.send(context.WithoutCancel(t.ctx), cs.id, blocks)
	})
	if err == nil {
		t.io.ReportRead(id)
	}
	return err
}

// blocks is the prompt as ACP content: the text, each image the agent can
// see, and a link to every other file.
func (proc *agentProcess) blocks(cs *chatSession, req agent.TurnRequest, turnID string, replay bool) ([]contentBlock, error) {
	text := req.Prompt
	if replay && req.Handoff == nil {
		events, _ := readEvents(cs.file.path)
		text = earlier(events, turnID) + text
	}
	out := handoffBlocks(req.Handoff, replay)
	if text != "" {
		out = append(out, contentBlock{Type: "text", Text: text})
	}
	for _, a := range req.Attachments {
		if a.IsImage() && proc.caps.PromptCapabilities.Image {
			raw, err := os.ReadFile(a.Path)
			if err != nil {
				return nil, err
			}
			out = append(out, contentBlock{Type: "image", MimeType: a.MimeType, Data: base64.StdEncoding.EncodeToString(raw)})
			continue
		}
		out = append(out, contentBlock{Type: "resource_link", Name: a.Name, URI: "file://" + a.Path, MimeType: a.MimeType})
	}
	return out, nil
}

// earlier is the conversation before turnID, for an agent that lost its own
// copy; the newest messages are kept when it is long.
func earlier(events []agent.Event, turnID string) string {
	var b strings.Builder
	for _, e := range events {
		if e.TurnID == turnID {
			continue
		}
		switch e.Kind {
		case agent.EventUserMessage:
			b.WriteString("User: " + e.Text + "\n\n")
		case agent.EventText:
			b.WriteString("You: " + e.Text + "\n\n")
		}
	}
	history := b.String()
	if history == "" {
		return ""
	}
	if len(history) > historyLimit {
		history = history[len(history)-historyLimit:]
	}
	return "Your session restarted. The conversation so far:\n\n" + history + "The user's new message:\n\n"
}

// running is the turn a session's update or request belongs to; nil while
// the session loads or runs nothing.
func (proc *agentProcess) running(sessionID string) *turnState {
	proc.mu.Lock()
	defer proc.mu.Unlock()
	cs := proc.bySession[sessionID]
	if cs == nil || cs.loading {
		return nil
	}
	return cs.turn
}

// notify reads the agent's session/update notifications into the turn of
// the session they name.
func (proc *agentProcess) notify(n stdiorpc.Notification) error {
	if n.Method != methodUpdate {
		return nil
	}
	var p updateParams
	if json.Unmarshal(n.Params, &p) != nil {
		return nil
	}
	if p.Update.SessionUpdate == updateConfig {
		proc.mu.Lock()
		cs := proc.bySession[p.SessionID]
		proc.mu.Unlock()
		if cs != nil {
			proc.setOptions(cs, p.Update.ConfigOptions)
		}
		return nil
	}
	if p.Update.SessionUpdate == updateMode {
		proc.mu.Lock()
		if cs := proc.bySession[p.SessionID]; cs != nil && p.Update.CurrentModeID != "" {
			cs.modes.CurrentModeID = p.Update.CurrentModeID
		}
		proc.mu.Unlock()
		return nil
	}
	if p.Update.SessionUpdate == updateInfo {
		if t := proc.running(p.SessionID); t != nil && p.Update.Title != nil {
			t.name(*p.Update.Title)
		}
		return nil
	}
	if t := proc.running(p.SessionID); t != nil {
		t.update(p.Update)
	}
	return nil
}

// request answers what the agent asks of the client: permission and
// questions. initialize declined file and terminal access.
func (proc *agentProcess) request(ctx context.Context, r stdiorpc.Request) (any, error) {
	if r.Method == methodElicit {
		var p elicitParams
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return nil, err
		}
		t := proc.running(p.SessionID)
		if t == nil {
			return elicitResult{Action: "cancel"}, nil
		}
		return t.ask(ctx, strings.Trim(string(r.ID), `"`), p), nil
	}
	if r.Method == methodGrokAsk {
		var p grokAskParams
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return nil, err
		}
		t := proc.running(p.SessionID)
		if t == nil {
			return grokAskResult{Outcome: "cancelled"}, nil
		}
		return t.askGrok(ctx, strings.Trim(string(r.ID), `"`), p), nil
	}
	if r.Method == methodGrokExitPlan {
		var p grokExitPlanParams
		if err := json.Unmarshal(r.Params, &p); err != nil {
			return nil, err
		}
		t := proc.running(p.SessionID)
		if t == nil {
			return grokExitPlanResult{Outcome: "request_changes", Feedback: "The turn ended before the user answered."}, nil
		}
		return t.approvePlan(ctx, strings.Trim(string(r.ID), `"`), p), nil
	}
	if r.Method != methodPermission {
		return nil, &stdiorpc.Error{Code: -32601, Message: "RepoGo does not answer " + r.Method}
	}
	var p permissionParams
	if err := json.Unmarshal(r.Params, &p); err != nil {
		return nil, err
	}
	cancelled := permissionResult{Outcome: permissionOutcome{Outcome: "cancelled"}}
	t := proc.running(p.SessionID)
	if t == nil {
		return cancelled, nil
	}
	picked, ok := t.permission(ctx, p)
	if !ok {
		return cancelled, nil
	}
	return permissionResult{Outcome: permissionOutcome{Outcome: "selected", OptionID: picked}}, nil
}

// reapable is idle: no chat's turn running, none for 30 minutes.
func (proc *agentProcess) reapable(cutoff time.Time) bool {
	if proc.busy() {
		return false
	}
	proc.mu.Lock()
	defer proc.mu.Unlock()
	return proc.lastUsed.Before(cutoff)
}

func (proc *agentProcess) exited() bool {
	select {
	case <-proc.client.Done():
		return true
	default:
		return false
	}
}

func (proc *agentProcess) isClosed() bool { proc.mu.Lock(); defer proc.mu.Unlock(); return proc.closed }

func (proc *agentProcess) close() {
	proc.mu.Lock()
	proc.closed = true
	sessions := slices.Collect(maps.Values(proc.chats))
	proc.mu.Unlock()
	for _, cs := range sessions {
		cs.end()
	}
	_ = proc.client.Close()
}
