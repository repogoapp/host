// Package chat is what a device can do to a chat: read it, send into it, start
// one, resolve, delete, and ship it. The chats.* methods are its wire.
package chat

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/chatsync"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/files"
	"github.com/repogoapp/host/internal/git"
	"github.com/repogoapp/host/internal/redact"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
)

// Sender queues a turn: the agent Manager, narrowed to what a chat needs.
type Sender interface {
	Send(req agent.TurnRequest) (agent.TurnStatus, error)
	Steer(req agent.TurnRequest) (agent.TurnStatus, bool, error)
	StopChat(chatID string) error
	// DeleteChat runs remove while nothing can start in the chat, then drops
	// the messages held there. It refuses while a turn runs or is about to.
	DeleteChat(chatID string, remove func() error) error
	List() []agent.TurnStatus
	Wait(ctx context.Context, turnID string) (agent.TurnStatus, string, error)
	// Fork copies an agent's session into a new one and answers its id.
	Fork(ctx context.Context, kind agent.Kind, req agent.ForkRequest) (string, error)
	// AnswerOnce is an agent's answer off any chat, as a new chat's title is named.
	AnswerOnce(ctx context.Context, kind agent.Kind, model, prompt string) (string, error)
}

// Transcripts is the provider-file side of a chat: its session files.
type Transcripts interface {
	Delete(kind agent.Kind, sessionID string) error
	Rename(kind agent.Kind, sessionID, title string) error
}

// Worktrees makes the worktree a new chat runs in: *git.Service.
type Worktrees interface {
	CreateWorktree(ctx context.Context, path, name, into string, from git.WorktreeFrom) (git.Worktree, error)
	DiscardWorktree(ctx context.Context, made git.Worktree) error
}

// Deps is everything a chat touches. Every field is required.
type Deps struct {
	// Self stamps which host these chats live on: two hosts can hold the same cwd.
	Self device.ID

	// ModelLabel names a row's model for the phone, from the agent's catalog.
	ModelLabel func(agent.Kind, string) string

	// Cache is not the copy of record, the provider files are, so every
	// method here tolerates it being stale.
	Cache       *store.Store
	Sender      Sender
	Sync        *chatsync.Syncer
	Transcripts Transcripts

	// Files contains a path before a chat starts in it.
	Files files.Container
	// Worktrees makes new chats' worktrees, in WorktreesDir.
	Worktrees    Worktrees
	WorktreesDir string
	// Locate finds the files a chat names, relative to its folder or absolute.
	Locate func(ctx context.Context, project string, paths []string) ([]files.Located, error)
	// Thumbnails is each file's small picture, "" for one without.
	Thumbnails func(context.Context, []files.Located) []string

	// Redact includes secrets known only to this host.
	Redact *redact.Vault
	Log    *slog.Logger
}

// Service is every chat workflow over its Deps.
type Service struct {
	use providerUse
	d   Deps
}

// New refuses Deps with a field unset rather than failing on first use.
func New(d Deps) (*Service, error) {
	var missing []string
	for _, f := range []struct {
		name  string
		unset bool
	}{
		{"Self", d.Self == ""}, {"ModelLabel", d.ModelLabel == nil}, {"Cache", d.Cache == nil}, {"Sender", d.Sender == nil}, {"Sync", d.Sync == nil},
		{"Transcripts", d.Transcripts == nil}, {"Files", d.Files == nil},
		{"Worktrees", d.Worktrees == nil}, {"WorktreesDir", d.WorktreesDir == ""}, {"Locate", d.Locate == nil}, {"Thumbnails", d.Thumbnails == nil},
	} {
		if f.unset {
			missing = append(missing, f.name)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("chat: missing %s", strings.Join(missing, ", "))
	}
	return &Service{d: d}, nil
}

// Self is the host these chats live on.
func (s *Service) Self() device.ID { return s.d.Self }

// ChatAlias is the common key for a request and its replies on the current wire.
func (s *Service) ChatAlias(id store.ChatID) (store.ChatID, error) {
	alias, err := s.d.Cache.ChatAlias(id)
	// A first turn can be stopped by its temporary key before the
	// provider reports a session and the store assigns a permanent ID.
	if errors.Is(err, store.ErrNotFound) && s.running(id) {
		return id, nil
	}
	return alias, err
}

// ParentAlias is the key a chat's children are saved under, from its assigned
// id or any of its sessions. Unlike ChatAlias it refuses a chat that isn't here.
func (s *Service) ParentAlias(id store.ChatID) (store.ChatID, error) {
	assigned, err := s.d.Cache.ResolveChatID(id)
	if err != nil {
		return "", err
	}
	return s.ChatAlias(assigned)
}

// CallerAlias accepts an assigned chat id or the active agent's native id.
// Closed sessions can't act for the chat they left.
func (s *Service) CallerAlias(id store.ChatID) (store.ChatID, error) {
	alias := s.d.Cache.HookAlias(id)
	if alias == "" && id != "" {
		return "", errkind.ErrDenied
	}
	return s.ChatAlias(alias)
}

// List is one page of chats. refresh re-sweeps the disk first: the periodic
// sweep is 30s behind, and pull-to-refresh must not be.
func (s *Service) List(ctx context.Context, q store.ChatQuery, refresh bool) (store.ChatPage, error) {
	if refresh {
		s.d.Sync.Once(ctx)
	}
	page, err := s.d.Cache.Chats(q)
	for i := range page.Chats {
		s.stamp(&page.Chats[i])
	}
	return page, err
}

// Info is one chat's row, stamped with this host: the cache does not know
// which device it is, and a row without a host cannot be acted on.
func (s *Service) Info(id store.ChatID) (store.Chat, error) {
	chat, err := s.d.Cache.Info(id)
	s.stamp(&chat)
	return chat, err
}

// Sync is the rows changed and chats deleted past the phone's cursor. It waits
// for the first sweep: a cache rebuilt at startup would read as most chats deleted.
func (s *Service) Sync(ctx context.Context, req store.SyncParams) (store.SyncResult, error) {
	if err := s.d.Sync.Imported(ctx); err != nil {
		return store.SyncResult{}, err
	}
	result, err := s.d.Cache.SyncChats(req, string(s.d.Self))
	for i := range result.Upsert {
		s.stamp(&result.Upsert[i])
	}
	return result, err
}

func (s *Service) stamp(c *store.Chat) { s.Stamp(c) }

// Stamp fills in what a chat row carries beyond the cache, as chats.info sends it.
func (s *Service) Stamp(c *store.Chat) { c.Stamp(string(s.d.Self), s.d.ModelLabel) }

// Queue is one chat's queued turns, read from state.db, where the Manager
// saves every change to them.
func (s *Service) Queue(id store.ChatID) (store.Queue, error) { return s.d.Cache.Queue(id) }

// Page selects a transcript read. A transcript opens at the bottom and pages
// upward, so the two directions need separate cursors; absent both, this is
// the live push cursor's read.
type Page struct {
	SinceIndex  int
	Limit       int
	Tail        bool
	BeforeIndex *int
}

func (s *Service) Messages(id store.ChatID, p Page) (store.Page, error) {
	var page store.Page
	var err error
	switch {
	case p.Tail:
		page, err = s.d.Cache.Tail(id, p.Limit)
	case p.BeforeIndex != nil:
		page, err = s.d.Cache.Before(id, *p.BeforeIndex, p.Limit)
	default:
		page, err = s.d.Cache.Messages(id, p.SinceIndex, p.Limit)
	}
	return page, err
}

// Outline is every prompt in one chat, for its timeline.
func (s *Service) Outline(id store.ChatID) (store.Outline, error) { return s.d.Cache.Outline(id) }

// AttachmentsQuery asks for one page of a chat's files.
type AttachmentsQuery struct {
	// From keeps one side's files, or both when empty.
	From store.AttachmentFrom
	// Before is the last page's Next, 0 for the newest files.
	Before int
	Limit  int
}

// AttachmentsPage is the files of one page, newest first.
type AttachmentsPage struct {
	Files []store.ChatAttachment
	// Total counts every page's files.
	Total int
	// Next is what the following page is Before, 0 at the end.
	Next       int
	Generation int64
}

// Attachments is what one chat's gallery shows: the files sent in it and the
// media its agent's replies show, newest first. A file no longer there is left
// out, and one named several times is listed where it was last, which takes
// reading the whole chat for any page. One message's files stay together, so a
// page may run past its limit.
func (s *Service) Attachments(ctx context.Context, id store.ChatID, q AttachmentsQuery) (AttachmentsPage, error) {
	if q.From != "" && q.From != store.AttachmentFromUser && q.From != store.AttachmentFromAgent {
		return AttachmentsPage{}, fmt.Errorf("%w: from is %q, not user or agent", errkind.ErrInvalid, q.From)
	}
	named, err := s.d.Cache.Attachments(id)
	if err != nil {
		return AttachmentsPage{}, err
	}
	var paths []string
	asked := map[string]int{} // a path as written, and its place in paths
	for _, f := range named.Files {
		if _, ok := asked[f.Path]; !ok && !f.Web() {
			asked[f.Path] = len(paths)
			paths = append(paths, f.Path)
		}
	}
	found, err := s.d.Locate(ctx, named.Cwd, paths)
	if err != nil {
		return AttachmentsPage{}, err
	}
	page := AttachmentsPage{Files: []store.ChatAttachment{}, Generation: named.Generation}
	var shown []files.Located // each of the page's files
	seen := map[string]bool{}
	for _, f := range named.Files {
		if q.From != "" && f.From != q.From {
			continue
		}
		var at files.Located
		if !f.Web() {
			if at = found[asked[f.Path]]; !at.Found {
				continue
			}
			f.Path, f.Size, f.Width, f.Height = at.Path, at.Size, at.Width, at.Height
		}
		if seen[f.Path] {
			continue
		}
		seen[f.Path] = true
		page.Total++
		if q.Before > 0 && f.Index >= q.Before || page.Next > 0 {
			continue
		}
		if n := len(page.Files); n >= q.Limit && f.Index != page.Files[n-1].Index {
			page.Next = page.Files[n-1].Index
			continue
		}
		page.Files = append(page.Files, f)
		shown = append(shown, at)
	}
	for i, thumb := range s.d.Thumbnails(ctx, shown) {
		page.Files[i].Thumb = thumb
	}
	return page, ctx.Err()
}

// Subagent is the transcript of an agent the call callID started, as the
// cache holds it: with agentKey that agent of a workflow, else the call's
// only one.
func (s *Service) Subagent(id store.ChatID, callID, agentKey string) (store.Subagent, []store.Message, error) {
	if id.SessionID() == "" || strings.TrimSpace(callID) == "" {
		return store.Subagent{}, nil, fmt.Errorf("%w: chat_id and call_id are required", errkind.ErrInvalid)
	}
	return s.d.Cache.SubagentMessages(id, callID, agentKey)
}

// Subagents is every agent the call callID started, a workflow's in the
// order its run started them.
func (s *Service) Subagents(id store.ChatID, callID string) ([]store.Subagent, error) {
	if id.SessionID() == "" || strings.TrimSpace(callID) == "" {
		return nil, fmt.Errorf("%w: chat_id and call_id are required", errkind.ErrInvalid)
	}
	return s.d.Cache.Subagents(id, callID)
}

// Turn is what chats.send and chats.start both run, in the shape a queued
// turn keeps: its prompt, its settings and its files. Per-turn, not stored;
// an empty setting is the agent's default.
type Turn struct {
	Prompt      string           `json:"prompt" doc:"The message text"`
	Config      agent.TurnConfig `json:"config" doc:"Model and modes; empty keeps the chat's own"`
	Attachments []agent.Upload   `json:"attachments" doc:"Files sent with it; usually empty"`

	// Device is the caller, set from its connection; see agent.TurnRequest.
	Device device.ID `json:"-"`
	// From is the chat whose agent sends this through RepoGo's tools, set by
	// the host; nil for a device.
	From *Caller `json:"-"`
}

// Caller is a chat sending or starting through its agent, with the settings
// its own turn runs with: the most the turn it sends may get.
type Caller struct {
	ChatID string
	Config agent.TurnConfig
	// App is the outside app the caller acts for; what it sends or starts runs as that app.
	App string
}

// Empty reports whether there is nothing to send.
func (t *Turn) Empty() bool {
	return strings.TrimSpace(t.Prompt) == "" && len(t.Attachments) == 0
}

// check runs before the turn is queued, so an empty prompt never reaches an
// agent, nor one broader than the agent that sent it.
func (t *Turn) check() error {
	if t.Empty() {
		return fmt.Errorf("%w: prompt is empty", errkind.ErrInvalid)
	}
	if t.From == nil {
		return nil
	}
	return CapConfig(&t.Config, t.From.Config)
}

// permissionRank orders permission modes from narrowest; the empty one is the
// agent's own default and counts as narrowest.
var permissionRank = map[agent.PermissionMode]int{
	"": 0, agent.PermissionApprovalRequired: 0, agent.PermissionAutoAcceptEdits: 1, agent.PermissionFullAccess: 2,
}

// checkIn is check for a turn into the chat id: what an agent leaves unnamed
// stays the chat's own, up to the sender's. In its own chat, a fork's, those
// are one, and check takes the sender's.
func (s *Service) checkIn(id store.ChatID, t *Turn) error {
	if t.From != nil && t.From.ChatID != string(id) {
		own, err := s.permissions(id)
		if err != nil {
			return err
		}
		if t.Config.PermissionMode == "" {
			t.Config.PermissionMode = narrower(own.PermissionMode, t.From.Config.PermissionMode)
		}
		// A sender in plan mode has check set it.
		if t.Config.Mode == "" && own.Mode == "plan" {
			t.Config.Mode = "plan"
		}
	}
	return t.check()
}

// permissions is the chat's own permission and mode: the narrowest of its
// row's and its running and waiting turns'. A waiting turn may be removed or
// held, so one broader than the chat raises nothing until it runs.
func (s *Service) permissions(id store.ChatID) (agent.TurnConfig, error) {
	info, err := s.d.Cache.Info(id)
	if err != nil {
		return agent.TurnConfig{}, err
	}
	own := agent.TurnConfig{PermissionMode: agent.PermissionMode(info.PermissionMode), Mode: info.Mode}
	for _, turn := range s.d.Sender.List() {
		if turn.ChatID != string(id) || turn.State != agent.StateQueued && turn.State != agent.StateRunning {
			continue
		}
		if turn.Config.PermissionMode != "" {
			own.PermissionMode = narrower(own.PermissionMode, turn.Config.PermissionMode)
		}
		if turn.Config.Mode == "plan" {
			own.Mode = "plan"
		}
	}
	return own, nil
}

// narrower is the lesser of two permissions. An empty or unfamiliar one asks
// first, named so that no agent's own default stands in for it.
func narrower(a, b agent.PermissionMode) agent.PermissionMode {
	if permissionRank[b] < permissionRank[a] {
		a = b
	}
	if permissionRank[a] == 0 {
		return agent.PermissionApprovalRequired
	}
	return a
}

// CapConfig keeps a turn an agent sends within the caller's own: an unset
// permission or mode takes the caller's, and a broader one is refused.
func CapConfig(cfg *agent.TurnConfig, caller agent.TurnConfig) error {
	// Unset would keep the target chat's own mode, which may be full access.
	if caller.PermissionMode == "" {
		caller.PermissionMode = agent.PermissionApprovalRequired
	}
	if cfg.PermissionMode == "" {
		cfg.PermissionMode = caller.PermissionMode
	}
	rank, known := permissionRank[cfg.PermissionMode]
	if !known || rank > permissionRank[caller.PermissionMode] {
		return fmt.Errorf("%w: permission_mode %q is broader than this chat's own (%q)",
			errkind.ErrDenied, cfg.PermissionMode, caller.PermissionMode)
	}
	if caller.Mode == "plan" {
		if cfg.Mode == "" {
			cfg.Mode = "plan"
		}
		if cfg.Mode != "plan" {
			return fmt.Errorf("%w: this chat is in plan mode, so what it sends must be too", errkind.ErrDenied)
		}
	}
	return nil
}

// senderApp is the outside app t is sent for; "" for the user and their agents.
func senderApp(t Turn) string {
	if t.From == nil {
		return ""
	}
	return t.From.App
}

// sideQuestion is prompt without a leading /btw, and whether it had one. A
// device's /btw goes into the running turn instead of the queue (the apps
// queue whatever is typed mid-turn), as plain text: agents run /btw only in
// their own terminal, and between turns, so the prefix would only be refused.
func sideQuestion(prompt string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimLeft(prompt, " \t\r\n"), "/btw")
	if !ok || rest != "" && !strings.ContainsAny(rest[:1], " \t\r\n") {
		return prompt, false
	}
	return strings.TrimSpace(rest), true
}

// enqueue saves the attachments and queues req with this turn's settings,
// or steers it into the chat's running turn.
func (s *Service) enqueue(t Turn, req agent.TurnRequest, steer bool) (agent.TurnStatus, bool, error) {
	attachments, err := agent.SaveUploads(t.Attachments)
	if err != nil {
		return agent.TurnStatus{}, false, err
	}
	req.Prompt, req.Config, req.Attachments, req.Device = t.Prompt, t.Config, attachments, t.Device
	if steer {
		return s.d.Sender.Steer(req)
	}
	status, err := s.d.Sender.Send(req)
	return status, false, err
}

// Send runs a turn in an existing chat. The reply arrives on the push lane like
// any other append to the session file chatlive is tailing.
func (s *Service) Send(id store.ChatID, t Turn) (agent.TurnStatus, error) {
	status, _, err := s.send(id, t, false, nil)
	return status, err
}

// MoveParent hands a child chat to whoever messages it: the agent chat
// parent, or the user (parent "") making it a chat of their own. Called before
// the send, so the turn runs as what the chat now is.
func (s *Service) MoveParent(id store.ChatID, parent string) error {
	_, err := s.d.Cache.MoveChatParent(id, store.ChatID(parent))
	return err
}

// Steer adds t to the chat's running turn when its agent reads input
// mid-turn, and otherwise sends it as Send does. steered means the agent has
// read it: until then it waits in the queue.
// Only a device steers: the running turn keeps its own permission, so an
// agent's words would run past the cap on what it sends. Its steer is sent.
func (s *Service) Steer(id store.ChatID, t Turn) (status agent.TurnStatus, steered bool, err error) {
	return s.send(id, t, t.From == nil, nil)
}

// Stop stops whatever the chat runs on this host, a turn its agent started
// included. With nothing running here, an active chat is settled instead; a
// terminal still running it reports working again on its next line.
func (s *Service) Stop(id store.ChatID) error {
	err := s.d.Sender.StopChat(string(id))
	if !errors.Is(err, agent.ErrNotFound) {
		return err
	}
	settled, settleErr := s.d.Cache.Interrupt(id, time.Now())
	if settleErr != nil {
		return settleErr
	}
	if !settled {
		return err
	}
	return nil
}

// ProviderChat checks that a single-session operation still targets the
// session the client sees. A stale alias must never resume a different agent.
func (s *Service) ProviderChat(id store.ChatID) (store.Chat, error) {
	current, err := s.d.Cache.CurrentSession(id)
	if err != nil {
		return store.Chat{}, err
	}
	if current != id || s.d.Cache.JoinedSource(id) {
		return store.Chat{}, errkind.ErrUnavailable.Errorf("the active session has changed")
	}
	if (store.ChatSession{Session: current}).Placeholder() {
		return store.Chat{}, errkind.ErrUnavailable.Errorf("no agent has this fork until its first message from the app")
	}
	return s.d.Cache.Info(current)
}

func (s *Service) send(id store.ChatID, t Turn, steer bool, expected *chatswitch.Head) (agent.TurnStatus, bool, error) {
	if err := s.use.enter(id); err != nil {
		return agent.TurnStatus{}, false, err
	}
	defer s.use.leave(id)
	if text, ok := sideQuestion(t.Prompt); ok {
		t.Prompt = text
		steer = steer || t.From == nil
	}
	if err := s.checkIn(id, &t); err != nil {
		return agent.TurnStatus{}, false, err
	}
	// Cwd and agent come from the chat, never the caller; that is why this is
	// remote-reachable and turns.create is not.
	var info store.Chat
	var err error
	native := id
	if expected == nil {
		info, err = s.ProviderChat(id)
	} else {
		_, active, readErr := s.d.Cache.WatchSource(id)
		if readErr != nil {
			return agent.TurnStatus{}, false, readErr
		}
		if active.Position != expected.Position || active.Session.Kind() != expected.Agent {
			return agent.TurnStatus{}, false, chatswitch.ErrStale
		}
		native = active.Session
		info, err = s.d.Cache.Info(id)
	}
	if err != nil {
		return agent.TurnStatus{}, false, err
	}
	// An agent's send with no model keeps the chat's own. A device's means
	// the agent's default: the app sends none when the user picks it.
	if t.From != nil && t.Config.Model == "" {
		t.Config.KeepModel = true
	}
	status, steered, err := s.enqueue(t, agent.TurnRequest{
		ChatID: string(id),
		Cwd:    info.CWD,
		Agent:  native.Kind(),
		// Continue the provider's own conversation; otherwise a reply forks the chat.
		SessionID: native.SessionID(),
		// A child stays one, whoever sends: its tools stay limited.
		Parent: string(info.ParentID),
		// An outside app's send runs as the app; anyone else's as them.
		App:    senderApp(t),
		Picked: expected != nil && t.From == nil,
	}, steer)
	if err != nil {
		return agent.TurnStatus{}, false, err
	}
	// Sending into a resolved chat reopens it: nobody types "unresolve" first.
	// Unconditional, unlike the hook path's replay guard: this is the user's act.
	if info.ResolvedAt != nil {
		// Fail-soft: the turn is queued, and the next sweep reopens the row.
		_ = s.d.Cache.SetResolved(id, false, time.Now())
	}
	return status, steered, nil
}

// Start is where a new chat runs: the project folder itself.
type Start struct {
	Path  string
	Agent string
	// Title names the chat. Empty has its agent name it after the start, on
	// the turn's model (see nameLater); until then it shows the prompt's opening words.
	Title string
	// Parent is the chat whose agent starts this one; empty for the user's.
	Parent string
	// Worktree runs the chat in a new worktree of Path's repository, from the
	// commit it says, named after Title, or two random words without one. The
	// zero value runs it in Path.
	Worktree git.WorktreeFrom
}

// Started is a new chat's first turn and the folder it runs in.
type Started struct {
	agent.TurnStatus
	Cwd string
}

// Start queues a new chat's first turn in the project folder, or in a new
// worktree of it. The chat id follows on turns.get once the agent opens it.
func (s *Service) Start(ctx context.Context, where Start, t Turn) (Started, error) {
	if err := t.check(); err != nil {
		return Started{}, err
	}
	if where.Agent == "" {
		return Started{}, fmt.Errorf("%w: agent is empty", errkind.ErrInvalid)
	}
	path, err := s.d.Files.Contain(where.Path)
	if err != nil {
		return Started{}, err
	}
	title := collapseTitle(where.Title)
	if utf8.RuneCountInString(title) > titleMaxRunes {
		return Started{}, fmt.Errorf("%w: the title is over %d characters", errkind.ErrInvalid, titleMaxRunes)
	}
	var made git.Worktree
	if where.Worktree.Start != "" {
		// The chat never falls back to the project folder: the user asked to
		// keep its changes out of there.
		made, err = s.d.Worktrees.CreateWorktree(ctx, path, cmp.Or(title, git.RandomName()), s.d.WorktreesDir, where.Worktree)
		if err != nil {
			return Started{}, err
		}
		path = made.Cwd
	}
	// No chat id yet: the Manager queues the turn under a placeholder and
	// renames it once the provider opens the session.
	status, _, err := s.enqueue(t, agent.TurnRequest{
		Cwd: path, Agent: agent.Kind(where.Agent), Title: title, Parent: where.Parent, App: senderApp(t),
	}, false)
	if err != nil {
		if where.Worktree.Start != "" {
			err = errors.Join(err, s.d.Worktrees.DiscardWorktree(context.WithoutCancel(ctx), made))
		}
		return Started{}, err
	}
	if title == "" && strings.TrimSpace(t.Prompt) != "" {
		go s.nameLater(status.TurnID, agent.Kind(where.Agent), t.Config.Model, t.Prompt)
	}
	return Started{TurnStatus: status, Cwd: path}, nil
}

// Waited is a turn as chats.wait reports it: where it stands and the agent's
// last message.
type Waited struct {
	Status agent.TurnStatus
	Reply  string
}

// Wait blocks until the turn ends or ctx does. A timeout leaves the turn running.
func (s *Service) Wait(ctx context.Context, turnID string) (Waited, error) {
	status, reply, err := s.d.Sender.Wait(ctx, turnID)
	return Waited{Status: status, Reply: reply}, err
}

// Resolve marks a chat's work done, or takes it back. Resolved chats leave the
// live list without being deleted; the done pile is a list with resolved=true.
func (s *Service) Resolve(id store.ChatID, resolved bool) (store.Chat, error) {
	if _, err := s.d.Cache.Info(id); err != nil {
		return store.Chat{}, err
	}
	if err := s.d.Cache.SetResolved(id, resolved, time.Now()); err != nil {
		return store.Chat{}, err
	}
	return s.Info(id)
}

// Pin puts a chat at the top of every device's list, or takes it off.
func (s *Service) Pin(id store.ChatID, pinned bool) (store.Chat, error) {
	if _, err := s.d.Cache.Info(id); err != nil {
		return store.Chat{}, err
	}
	if err := s.d.Cache.SetChatPinned(id, pinned, time.Now()); err != nil {
		return store.Chat{}, err
	}
	return s.Info(id)
}

// Update is what a user changes on a chat; a nil field is left as it is.
type Update struct {
	Title *string `json:"title" doc:"The new title"`
}

// titleMaxRunes keeps a title to what a list row and the CLI's picker show.
const titleMaxRunes = 120

// Update applies the fields the caller set. A title is written to the
// provider's own files, so `claude --resume` and Codex's picker show it too.
// RepoGo keeps the title of a chat with no one file for it.
func (s *Service) Update(id store.ChatID, u Update) (store.Chat, error) {
	if u.Title != nil {
		if err := s.setTitle(id, *u.Title); err != nil {
			return store.Chat{}, err
		}
	}
	return s.Info(id)
}

func (s *Service) setTitle(id store.ChatID, title string) error {
	id, err := s.ChatAlias(id)
	if err != nil {
		return err
	}
	if err := s.use.enter(id); err != nil {
		return err
	}
	defer s.use.leave(id)
	title = collapseTitle(title)
	if title == "" {
		return fmt.Errorf("%w: the title is empty", errkind.ErrInvalid)
	}
	if utf8.RuneCountInString(title) > titleMaxRunes {
		return fmt.Errorf("%w: the title is over %d characters", errkind.ErrInvalid, titleMaxRunes)
	}
	if !s.d.Cache.OwnsTitle(id) {
		if _, err := s.ProviderChat(id); err != nil {
			return err
		}
		if err := s.d.Transcripts.Rename(id.Kind(), id.SessionID(), title); err != nil {
			return err
		}
	}
	return s.d.Cache.SetTitle(id, title)
}

// collapseTitle puts a title on one line, the way a list row shows it.
func collapseTitle(title string) string { return strings.Join(strings.Fields(title), " ") }

// staleActivity is how long a chat's active status holds without a new word.
// A CLI run outside this host shows only through hooks and file writes, and
// one that exits mid-turn never says so; that must not make a chat undeletable.
const staleActivity = 2 * time.Minute

// Delete retires all ranges, preserving files continued outside the chat. Held
// messages go with it; a turn running or about to start refuses it.
func (s *Service) Delete(id store.ChatID) error {
	id, err := s.ChatAlias(id)
	if err != nil {
		return err
	}
	if err := s.use.tryBegin(id); err != nil {
		return err
	}
	defer s.use.end(id)
	chat, err := s.d.Cache.Info(id)
	if err != nil {
		return err
	}
	if chat.Status.Active() && time.Since(time.UnixMilli(chat.StatusAt)) < staleActivity {
		return agent.ErrWorking
	}
	return s.d.Sender.DeleteChat(string(id), func() error {
		if s.d.Cache.JoinedSource(id) {
			return s.d.Sync.DeleteJoined(id, chat.CWD)
		}
		if err := s.d.Transcripts.Delete(id.Kind(), id.SessionID()); err != nil && !errors.Is(err, session.ErrNotFound) {
			return err
		}
		return s.d.Cache.Delete(id)
	})
}

// running reports whether this host has a turn queued or running in the chat.
func (s *Service) running(id store.ChatID) bool {
	for _, t := range s.d.Sender.List() {
		if t.ChatID == string(id) && (t.State == agent.StateQueued || t.State == agent.StateRunning) {
			return true
		}
	}
	return false
}
