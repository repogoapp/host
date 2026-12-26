// Package chat is what a device can do to a chat: read it, send into it, start
// one, resolve, delete, and ship it. The chats.* methods are its wire.
package chat

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatsync"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/files"
	"github.com/repogoapp/host/internal/session"
	"github.com/repogoapp/host/internal/store"
)

// Sender queues a turn: the agent Manager, narrowed to what a chat needs.
type Sender interface {
	Send(req agent.TurnRequest) (agent.TurnStatus, error)
	Steer(req agent.TurnRequest) (agent.TurnStatus, bool, error)
	StopChat(chatID string) error
	List() []agent.TurnStatus
	Wait(ctx context.Context, turnID string) (agent.TurnStatus, string, error)
	// Fork copies an agent's session into a new one and answers its id.
	Fork(ctx context.Context, kind agent.Kind, req agent.ForkRequest) (string, error)
	// AnswerOnce is an agent's answer off any chat, as a new chat's title is named.
	AnswerOnce(ctx context.Context, kind agent.Kind, model, prompt string) (string, error)
}

// Transcripts is the provider-file side of a chat: its session files.
type Transcripts interface {
	Delete(sessionID string) error
	Rename(sessionID, title string) error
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

	// Log is where naming a new chat reports why it failed; nil logs nothing.
	Log *slog.Logger
}

// Service is every chat workflow over its Deps.
type Service struct {
	d Deps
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

// check runs before the turn is queued, so an empty prompt never reaches an
// agent, nor one broader than the agent that sent it.
func (t *Turn) check() error {
	if strings.TrimSpace(t.Prompt) == "" && len(t.Attachments) == 0 {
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
	status, _, err := s.send(id, t, false)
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
// mid-turn, and otherwise sends it as Send does; steered says which.
// Only a device steers: the running turn keeps its own permission, so an
// agent's words would run past the cap on what it sends. Its steer is sent.
func (s *Service) Steer(id store.ChatID, t Turn) (status agent.TurnStatus, steered bool, err error) {
	return s.send(id, t, t.From == nil)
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

func (s *Service) send(id store.ChatID, t Turn, steer bool) (agent.TurnStatus, bool, error) {
	if text, ok := sideQuestion(t.Prompt); ok {
		t.Prompt = text
		steer = steer || t.From == nil
	}
	if err := t.check(); err != nil {
		return agent.TurnStatus{}, false, err
	}
	// Cwd and agent come from the chat, never the caller; that is why this is
	// remote-reachable and turns.create is not.
	info, err := s.d.Cache.Info(id)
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
		Agent:  agent.Kind(info.Agent),
		// Continue the provider's own conversation; otherwise a reply forks the chat.
		SessionID: id.SessionID(),
		// A child stays one, whoever sends: its tools stay limited.
		Parent: string(info.ParentID),
		// An outside app's send runs as the app; anyone else's as them.
		App: senderApp(t),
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
}

// Start queues a new chat's first turn in the project folder. The chat id
// follows on turns.get once the agent opens it.
func (s *Service) Start(where Start, t Turn) (agent.TurnStatus, error) {
	if err := t.check(); err != nil {
		return agent.TurnStatus{}, err
	}
	if where.Agent == "" {
		return agent.TurnStatus{}, fmt.Errorf("%w: agent is empty", errkind.ErrInvalid)
	}
	path, err := s.d.Files.Contain(where.Path)
	if err != nil {
		return agent.TurnStatus{}, err
	}
	title := collapseTitle(where.Title)
	if utf8.RuneCountInString(title) > titleMaxRunes {
		return agent.TurnStatus{}, fmt.Errorf("%w: the title is over %d characters", errkind.ErrInvalid, titleMaxRunes)
	}
	// No chat id yet: the Manager queues the turn under a placeholder and
	// renames it once the provider opens the session.
	status, _, err := s.enqueue(t, agent.TurnRequest{
		Cwd: path, Agent: agent.Kind(where.Agent), Title: title, Parent: where.Parent, App: senderApp(t),
	}, false)
	if err == nil && title == "" && strings.TrimSpace(t.Prompt) != "" {
		go s.nameLater(status.TurnID, agent.Kind(where.Agent), t.Config.Model, t.Prompt)
	}
	return status, err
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
func (s *Service) Update(id store.ChatID, u Update) (store.Chat, error) {
	if _, err := s.d.Cache.Info(id); err != nil {
		return store.Chat{}, err
	}
	if u.Title != nil {
		if err := s.setTitle(id, *u.Title); err != nil {
			return store.Chat{}, err
		}
	}
	return s.Info(id)
}

func (s *Service) setTitle(id store.ChatID, title string) error {
	title = collapseTitle(title)
	if title == "" {
		return fmt.Errorf("%w: the title is empty", errkind.ErrInvalid)
	}
	if utf8.RuneCountInString(title) > titleMaxRunes {
		return fmt.Errorf("%w: the title is over %d characters", errkind.ErrInvalid, titleMaxRunes)
	}
	if err := s.d.Transcripts.Rename(id.SessionID(), title); err != nil {
		return err
	}
	return s.d.Cache.SetTitle(id, title)
}

// collapseTitle puts a title on one line, the way a list row shows it.
func collapseTitle(title string) string { return strings.Join(strings.Fields(title), " ") }

// staleActivity is how long a chat's active status holds without a new word.
// A CLI run outside this host shows only through hooks and file writes, and
// one that exits mid-turn never says so; that must not make a chat undeletable.
const staleActivity = 2 * time.Minute

// Delete removes a chat for good: the provider's session files, then the
// cache row. A chat with a turn in flight is refused; stop it first.
func (s *Service) Delete(id store.ChatID) error {
	chat, err := s.d.Cache.Info(id)
	if err != nil {
		return err
	}
	fresh := chat.Status.Active() && time.Since(time.UnixMilli(chat.StatusAt)) < staleActivity
	if fresh || s.running(id) {
		return fmt.Errorf("%w: the chat has a turn in progress; stop it first", errkind.ErrInvalid)
	}
	if err := s.d.Transcripts.Delete(id.SessionID()); err != nil && !errors.Is(err, session.ErrNotFound) {
		return err
	}
	return s.d.Cache.Delete(id)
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
