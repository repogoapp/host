// Package push sends alerts to the paired phones: a chat waiting on the user
// or ending, a plugin's notice, a reminder, low battery. APNs for iOS, FCM
// data messages for Android. The push service holds both keys, so every send
// is a push request on the host's link to it. Each alert is sealed for its
// phone (pushseal); a phone that can't open sealed alerts gets none.
package push

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/approvals"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/jsonrpc"
	"github.com/repogoapp/host/internal/power"
	"github.com/repogoapp/host/internal/pushgate"
	"github.com/repogoapp/host/internal/pushseal"
	"github.com/repogoapp/host/internal/release"
	"github.com/repogoapp/host/internal/reminder"
)

// The low-battery alert goes out once as the Mac's battery alone drops below
// lowBatteryAt, and again below power.LowBattery, where a closed Mac sleeps;
// neither repeats until it has climbed past lowBatteryRearm or been plugged in.
const (
	lowBatteryAt    = 10
	lowBatteryRearm = 15
)

// Sender delivers one push: the push service's client (pushservice).
type Sender interface {
	Push(ctx context.Context, req pushgate.PushRequest) error
}

// ErrOff is a push not sent because the user turned notifications off.
var ErrOff = errors.New("push: notifications are off on this host")

// While is s while on reports true; otherwise a push fails with ErrOff and
// nothing leaves the host.
func While(on func() bool, s Sender) Sender { return whileSender{s, on} }

type whileSender struct {
	Sender
	on func() bool
}

func (w whileSender) Push(ctx context.Context, req pushgate.PushRequest) error {
	if !w.on() {
		return ErrOff
	}
	return w.Sender.Push(ctx, req)
}

// Send has s deliver req. dead reports Apple saying the token is
// gone, for the caller to forget; any other failure is only logged.
func Send(ctx context.Context, s Sender, log *slog.Logger, req pushgate.PushRequest) (dead bool) {
	dead, err := Try(ctx, s, req)
	switch {
	case dead:
		log.Warn("push: token is dead", "push_type", req.PushType, "environment", req.Environment, "err", err)
	case err != nil:
		log.Debug("push: not delivered", "push_type", req.PushType, "err", err)
	}
	return dead
}

// Try is Send for a caller that retries: dead is a token Apple will never
// take, with err saying why; otherwise err is a failure worth trying again.
func Try(ctx context.Context, s Sender, req pushgate.PushRequest) (dead bool, err error) {
	err = s.Push(ctx, req)
	var rpcErr *jsonrpc.Error
	if errors.As(err, &rpcErr) && rpcErr.Code == jsonrpc.CodeNotFound {
		return true, err
	}
	return false, err
}

type Notifier struct {
	store *device.Store
	send  Sender
	log   *slog.Logger

	// The low-battery alert and the one before sleep have gone out; Battery's
	// one caller owns them.
	warned, sleeping bool
}

func New(store *device.Store, send Sender, log *slog.Logger) *Notifier {
	return &Notifier{store: store, send: send, log: log}
}

// Battery takes each battery reading in turn and alerts the phones when the
// host is about to die unplugged, so a task on it is not lost to a dark screen.
func (n *Notifier) Battery(ctx context.Context, b power.Battery) {
	switch {
	case b.Percent > lowBatteryRearm || b.PluggedIn:
		n.warned, n.sleeping = false, false
	case !n.sleeping && b.Low(power.LowBattery):
		n.warned, n.sleeping = true, true
		n.push(ctx, note{
			title:    "Battery almost empty",
			body:     fmt.Sprintf("Your environment has %d%% battery left and sleeps if its lid is closed. Plug it in to stay connected.", b.Percent),
			collapse: "battery",
			fields:   map[string]string{"host_id": n.hostID()},
			urgent:   true,
		})
	case !n.warned && b.Present && b.Percent < lowBatteryAt:
		n.warned = true
		n.push(ctx, note{
			title:    "Low battery",
			body:     fmt.Sprintf("Your environment has %d%% battery left. Plug it in to keep your work running.", b.Percent),
			collapse: "battery",
			fields:   map[string]string{"host_id": n.hostID()},
		})
	}
}

// BrowserRequest wakes the one phone an agent wants to drive the browser on,
// when it is not connected to be asked. Opening the app fetches the request
// with browser.pending.
func (n *Notifier) BrowserRequest(ctx context.Context, to device.ID, requestID string) {
	m := note{
		title:    "Browser needed",
		body:     "An agent wants to use the browser in RepoGo. Open the app to let it.",
		collapse: "browser:" + requestID,
		fields:   map[string]string{"host_id": n.hostID(), "kind": "browser_request", "request_id": requestID},
	}
	for _, peer := range n.store.Peers() {
		if peer.ID == to {
			n.pushPeer(ctx, peer, m)
		}
	}
}

// AssistantStopped tells the one device that started a voice assistant's
// session that it stopped as the device left Remote Desktop. Each its own
// notice; the app shows it as its own alert while open, as a turn's end.
func (n *Notifier) AssistantStopped(ctx context.Context, to device.ID, assistant, session string) {
	m := note{
		title:    assistant + " stopped",
		body:     "Your Remote Desktop connection ended, so " + assistant + " was stopped.",
		collapse: "assistant-stopped:" + session,
		fields:   map[string]string{"host_id": n.hostID(), "kind": "assistant_stopped"},
	}
	for _, peer := range n.store.Peers() {
		if peer.ID != to {
			continue
		}
		n.pushPeer(ctx, peer, m)
		return
	}
	n.log.Debug("push: assistant stopped, no such device", "device", to)
}

// Approval asks every paired phone a question the host waits on: "Claude
// asks: Ring Ada?". A tap opens the app, whose sheet answers it; the alert
// itself never does, since only the sheet shows the full detail.
func (n *Notifier) Approval(ctx context.Context, a approvals.Approval) {
	m := note{
		title: a.Asker + " asks", body: a.Title, collapse: "approval:" + a.ID,
		fields: map[string]string{"host_id": n.hostID(), "kind": "approval", "approval_id": a.ID},
		// So the phone has the question before the user opens it.
		wake:   true,
		urgent: true,
	}
	if a.To == "" {
		n.push(ctx, m)
		return
	}
	// A question for the one device that tapped.
	if peer, err := n.store.Peer(device.ID(a.To)); err == nil {
		n.pushPeer(ctx, peer, m)
	}
}

// DevicePaired tells every other paired phone that joined can now reach this
// environment, so a pairing the user didn't make stands out. A tap opens the
// environment's settings, where Paired Devices removes it. The new device has
// no push set up yet, and is skipped anyway.
func (n *Notifier) DevicePaired(ctx context.Context, joined device.Peer) {
	n.pushOthers(ctx, joined.ID, note{
		title:    "New device paired",
		body:     cmp.Or(joined.Label, "A device") + " can now reach this environment. If you didn't pair it, remove it in Paired Devices.",
		collapse: "paired:" + string(joined.ID),
		fields:   map[string]string{"host_id": n.hostID(), "kind": "device_paired"},
	})
}

// DeviceRemoved tells every phone but the one that removed it that removed
// can no longer reach this environment, so a removal the user didn't make
// stands out; a tap opens the environment's settings. The removed device hears
// too, on the push target it had, since its next connection is refused.
func (n *Notifier) DeviceRemoved(ctx context.Context, removed device.Peer, by device.ID) {
	name := cmp.Or(removed.Label, "A device")
	n.pushOthers(ctx, by, note{
		title:    "Device removed",
		body:     name + " can no longer reach this environment. If you didn't remove it, check Paired Devices.",
		collapse: "removed:" + string(removed.ID),
		fields:   map[string]string{"host_id": n.hostID(), "kind": "device_removed"},
	})
	n.pushPeer(ctx, removed, note{
		title:    "Removed from this environment",
		body:     "This device can no longer reach it. Pair it again to use it here.",
		collapse: "removed:" + string(removed.ID),
		fields:   map[string]string{"host_id": n.hostID()},
	})
}

// AppRevoked tells every phone but the one that revoked it that an app outside
// RepoGo was signed out; a tap opens the environment's Connected Apps.
func (n *Notifier) AppRevoked(ctx context.Context, app string, by device.ID) {
	n.pushOthers(ctx, by, note{
		title:    app + " disconnected",
		body:     app + " can no longer reach this environment. If you didn't revoke it, check Connected Apps.",
		collapse: "connected:" + app,
		fields:   map[string]string{"host_id": n.hostID(), "kind": "app_disconnected"},
	})
}

// AppTokenCopied tells every phone that an app's refresh token was used
// twice, which can mean it was copied: the host signed the app out, both the
// copy and the app itself. A tap opens Connected Apps, where it signs in again.
func (n *Notifier) AppTokenCopied(ctx context.Context, app string) {
	n.push(ctx, note{
		title:    app + " was signed out",
		body:     "Its sign-in was used twice, which can mean it was copied. Sign it in again if it's yours.",
		collapse: "connected:" + app,
		fields:   map[string]string{"host_id": n.hostID(), "kind": "app_disconnected"},
	})
}

// PluginKey tells every phone but the one that did it that a plugin's key was
// made (or replaced) or deleted. A key lets anyone holding it call the
// plugin's HTTP methods from the internet, so one the user didn't make should
// stand out; one made from the machine (`repogo keys`) tells every phone.
func (n *Notifier) PluginKey(ctx context.Context, plugin string, made bool, by device.ID) {
	m := note{
		title:    "New key for the " + plugin + " plugin",
		body:     "Anyone with it can call the plugin's HTTP methods. If you didn't make it, revoke it on the plugin's page.",
		collapse: "plugin-key:" + plugin,
		fields:   map[string]string{"host_id": n.hostID(), "kind": "plugin_key", "plugin": plugin},
	}
	if !made {
		m.title = "The " + plugin + " plugin's key was revoked"
		m.body = "Its HTTP methods that take a key stop answering calls."
	}
	n.pushOthers(ctx, by, m)
}

// SignInAsked is an app outside RepoGo asking to sign in: its name, where its
// sign-in page answers (claude.ai), and the sign-in's id, which a tap opens.
type SignInAsked struct {
	App, RedirectHost, ID string
}

// SignInAsking tells every phone that an app is asking to sign in, since its
// page may be on a computer, whose Open RepoGo link reaches no phone. A tap
// opens the Allow sheet for that sign-in; it says to allow only one the user
// started, since anyone with the address can start one.
func (n *Notifier) SignInAsking(ctx context.Context, s SignInAsked) {
	n.push(ctx, note{
		title:    s.App + " wants to connect",
		body:     s.RedirectHost + ". Allow it only if you just started this sign-in.",
		collapse: "sign-in:" + s.ID,
		fields:   map[string]string{"host_id": n.hostID(), "kind": "mcp_sign_in", "request_id": s.ID},
	})
}

// AppConnected is an app outside RepoGo let in to the environment's MCP
// server: its name, the one plugin it reaches ("" for the environment), what
// it may call, and the phone that tapped Allow.
type AppConnected struct {
	App, Plugin string
	// Tools is what it may call, as said: "all tools", "3 tools".
	Tools string
	By    device.ID
}

// AppConnected tells every phone but the one that allowed it that an app
// got in, so a sign-in the user didn't make stands out. A tap opens the
// environment's Connected Apps, where it's revoked.
func (n *Notifier) AppConnected(ctx context.Context, c AppConnected) {
	reach := c.Tools
	if c.Plugin != "" {
		reach = c.Plugin + " plugin, " + c.Tools
	}
	from := ""
	if peer, err := n.store.Peer(c.By); err == nil && peer.Label != "" {
		from = "Allowed from " + peer.Label + " · "
	}
	n.pushOthers(ctx, c.By, note{
		title:    c.App + " connected",
		body:     from + reach + ". If this wasn't you, revoke it in Connected Apps.",
		collapse: "connected:" + c.App,
		fields:   map[string]string{"host_id": n.hostID(), "kind": "app_connected"},
	})
}

// PluginNotice is a plugin's alert: `plugins.Notice` as this package takes it.
type PluginNotice struct {
	Plugin, Root, Title, Body, Page, Collapse, URL string
	// Priority "high" breaks through Focus, as an approval does; else normal.
	Priority string
}

// Plugin pushes a plugin's alert to every paired phone. A tap opens the
// notice's link if it has one, else the project's page it names.
func (n *Notifier) Plugin(ctx context.Context, notice PluginNotice) {
	collapse := notice.Collapse
	if collapse == "" {
		collapse = notice.Plugin + ":" + notice.Title
	}
	n.push(ctx, note{
		title: notice.Title, body: notice.Body, thread: "plugin:" + notice.Plugin, collapse: collapse,
		fields: map[string]string{"host_id": n.hostID(), "project": notice.Root, "page": notice.Page, "url": notice.URL},
		urgent: notice.Priority == "high",
	})
}

// Reminder pushes a reminder to every paired phone. A tap opens its chat,
// as a turn's alert does; one fired late says by how much.
func (n *Notifier) Reminder(ctx context.Context, r reminder.Alert) {
	body := r.Text
	if r.Late >= time.Minute {
		body += fmt.Sprintf(" (%d min late)", int(r.Late.Minutes()))
	}
	thread := r.ChatID
	if thread == "" {
		thread = "reminders"
	}
	n.push(ctx, note{
		title: "Reminder", body: body, thread: thread, collapse: "reminder:" + r.ID,
		fields: map[string]string{"host_id": n.hostID(), "chat_id": r.ChatID},
	})
}

// TestAlert is an alert a developer wrote, for trying what a phone shows.
type TestAlert struct {
	Title, Subtitle, Body string
	// Urgent breaks through Focus, as an approval does.
	Urgent bool
	// Fields are what a tap reads, such as chat_id; host_id is this host's
	// unless given.
	Fields map[string]string
}

// Test pushes a to one paired phone, or to every one when to is empty, and
// reports how many could take an alert. A later one with the same title
// replaces the earlier.
func (n *Notifier) Test(ctx context.Context, to device.ID, a TestAlert) int {
	fields := map[string]string{"host_id": n.hostID()}
	maps.Copy(fields, a.Fields)
	m := note{
		title: a.Title, subtitle: a.Subtitle, body: a.Body, thread: "test", collapse: "test:" + a.Title,
		fields: fields, urgent: a.Urgent,
	}
	sent := 0
	for _, peer := range n.store.Peers() {
		if (to == "" || peer.ID == to) && n.pushPeer(ctx, peer, m) {
			sent++
		}
	}
	return sent
}

func (n *Notifier) hostID() string { return string(n.store.Identity().ID) }

// note is one alert as both services show it: its text, the group it joins
// (iOS's thread-id), the id a later one replaces it by, and the fields a tap
// reads (which chat, project or page it opens).
type note struct {
	title, body string
	// subtitle sits between the title and body (in the header on Android).
	subtitle string
	thread   string
	collapse string
	fields   map[string]string
	// wake has iOS also wake the app in the background (content-available),
	// so it can fetch what the alert is about before the user opens it.
	wake bool
	// urgent is an alert the user is waiting to act on: Time Sensitive on iOS,
	// so it breaks through Focus, and the "Needs you" channel on Android.
	urgent bool
	// reply is a turn end's rows (Reply's JSON), sealed in the box for a
	// phone that saves them, when the push still fits (Notifier.sealed).
	reply json.RawMessage
}

// sealedAlert is what an iOS alert's box holds: everything the phone shows
// or a tap reads, which the notification service extension puts back.
type sealedAlert struct {
	Title    string            `json:"title"`
	Subtitle string            `json:"subtitle,omitempty"`
	Body     string            `json:"body"`
	Thread   string            `json:"thread,omitempty"`
	Fields   map[string]string `json:"fields,omitempty"`
	// At is when the host sent it (Unix ms), inside the box so the service can't
	// change it: a phone refuses an alert too old, or one it already opened.
	At int64 `json:"at"`
	// Reply is a turn end's rows (Reply's JSON), for a phone that saves them.
	Reply json.RawMessage `json:"reply,omitempty"`
}

// sealedAPNs is the alert for a phone whose notification service extension
// opens boxes: fixed text that shows if it can't, mutable-content so iOS runs
// it, and the box beside `aps` with the host that sealed it.
func (m note) sealedAPNs(key []byte, host string, at int64) ([]byte, error) {
	return m.apns(key, host, at, false)
}

// sealedAPNsWithReply is sealedAPNs with the turn's rows in the box, deflated.
func (m note) sealedAPNsWithReply(key []byte, host string, at int64) ([]byte, error) {
	return m.apns(key, host, at, true)
}

func (m note) apns(key []byte, host string, at int64, withReply bool) ([]byte, error) {
	alert, seal := sealedAlert{m.title, m.subtitle, m.body, m.thread, m.fields, at, nil}, pushseal.Seal
	if withReply {
		alert.Reply, seal = m.reply, pushseal.SealDeflated
	}
	env, err := seal(key, host, pushseal.Alert, "", alert)
	if err != nil {
		return nil, err
	}
	aps := map[string]any{
		"alert": map[string]string{"title": "RepoGo", "body": "New notification"},
		"sound": "default", "mutable-content": 1,
	}
	if m.wake {
		aps["content-available"] = 1
	}
	if m.urgent {
		aps["interruption-level"] = "time-sensitive"
	}
	return json.Marshal(map[string]any{
		"aps":     aps,
		"host_id": host,
		"sealed":  env,
	})
}

// fcm is the alert as an FCM data message, which the Android app draws:
// kind alert, so it tells alerts from Live Updates, the alert's own kind (a
// browser request) as alert_kind, and when it was sent, as sealedAlert.At.
func (m note) fcm(at int64) []byte { return Data(m.fcmFields(at)) }

func (m note) fcmFields(at int64) map[string]any {
	data := map[string]any{"kind": "alert", "title": m.title, "body": m.body, "thread": m.thread, "collapse": m.collapse,
		"timestamp": strconv.FormatInt(at, 10)}
	if m.subtitle != "" {
		data["subtitle"] = m.subtitle
	}
	if m.urgent {
		data["priority"] = "high"
	}
	for k, v := range m.fields {
		if k == "kind" {
			k = "alert_kind"
		}
		data[k] = v
	}
	return data
}

// sealedFCM is the alert's data map sealed for an Android phone.
func (m note) sealedFCM(key []byte, host string, at int64) ([]byte, error) {
	return SealData(key, host, m.fcm(at))
}

// sealedFCMWithReply is sealedFCM with the turn's rows in the map as
// `reply`, their JSON as a string, and the box deflated.
func (m note) sealedFCMWithReply(key []byte, host string, at int64) ([]byte, error) {
	fields := m.fcmFields(at)
	fields["reply"] = string(m.reply)
	return SealDataDeflated(key, host, Data(fields))
}

// push sends one alert to every paired phone with a token.
func (n *Notifier) push(ctx context.Context, m note) {
	n.pushOthers(ctx, "", m)
}

// pushOthers excludes the phone that already knows or couldn't take the
// alert, and quiet ones, which are woken only for a turn they sent.
func (n *Notifier) pushOthers(ctx context.Context, except device.ID, m note) {
	for _, peer := range n.store.Peers() {
		quiet := peer.Push != nil && peer.Push.Quiet
		if peer.ID != except && !quiet {
			n.pushPeer(ctx, peer, m)
		}
	}
}

// pushSender sends a chat's alert to the phone that sent its turn, the one
// the user has with them; every other open app shows its in-app alert. It
// goes to every phone when no phone sent the turn, or the sender was removed
// or can't take sealed alerts. A send that fails is not resent to the rest.
func (n *Notifier) pushSender(ctx context.Context, sender device.ID, m note) {
	if sender != "" {
		if peer, err := n.store.Peer(sender); err == nil && n.pushPeer(ctx, peer, m) {
			return
		}
	}
	n.pushOthers(ctx, sender, m)
}

// NeedsYou is a chat blocked on the user, as the app's own alert shows it:
// the chat, who asks where, and what it asks. Messaged takes one too, for a
// chat that isn't blocked.
type NeedsYou struct {
	ChatID, Agent, Project string
	// CWD is the chat's folder, which names the project icon the phone shows.
	CWD string
	// RootCommit is the project's first commit, which groups its alerts
	// (projectGroup); empty for a folder.
	RootCommit string
	// Sender is the device that sent the turn, empty for none.
	Sender device.ID
	// Prompt is the chat's last user message; Title the chat's.
	Prompt, Title string
	// Question is a form to answer rather than a call to approve.
	Question bool
	// Ask is what it wants: the question, the call and its target, or the message.
	Ask string
}

// NeedsYouAlert alerts the phones that a chat waits on the user. It replaces
// the chat's earlier alert, and a tap opens the chat to answer.
func (n *Notifier) NeedsYouAlert(ctx context.Context, w NeedsYou) {
	what := "needs approval"
	fallback := "Approval needed"
	if w.Question {
		what, fallback = "has a question", "Question for you"
	}
	n.pushSender(ctx, w.Sender, note{
		title:    clip(cmp.Or(oneLine(w.Title), oneLine(w.Prompt), fallback), 80),
		subtitle: who(w.Agent, what, w.Project),
		body:     clip(cmp.Or(oneLine(w.Ask), fallback), 240),
		thread:   projectGroup(w.RootCommit, n.hostID(), w.CWD, w.ChatID), collapse: w.ChatID,
		fields: map[string]string{"host_id": n.hostID(), "chat_id": w.ChatID, "kind": "needs_you", "project": w.CWD},
		urgent: true,
	})
}

// Messaged alerts the phones that an agent wrote to the user mid-turn. The
// agent works on, so it isn't urgent and leaves an approval's alert up; the
// chat's next message replaces it. A tap opens the chat.
func (n *Notifier) Messaged(ctx context.Context, w NeedsYou) {
	text := oneLine(w.Ask)
	if text == "" {
		return
	}
	n.pushSender(ctx, w.Sender, note{
		title:    clip(cmp.Or(oneLine(w.Title), oneLine(w.Prompt), "Message for you"), 80),
		subtitle: who(w.Agent, "messaged you", w.Project),
		body:     clip(text, 240),
		thread:   projectGroup(w.RootCommit, n.hostID(), w.CWD, w.ChatID), collapse: "message:" + w.ChatID,
		fields: map[string]string{"host_id": n.hostID(), "chat_id": w.ChatID, "kind": "message", "project": w.CWD},
	})
}

// AskOf is what an approval asks, for its alert: a question's text, or the
// call and what it acts on ("Edit: /w/a.go"), said once when the title already
// names it ("npm test", "Editing /w/a.go").
func AskOf(a *agent.Approval) (ask string, question bool) {
	if a == nil {
		return "", false
	}
	if a.Kind == agent.ApprovalQuestion || len(a.Questions) > 0 {
		if len(a.Questions) == 0 {
			return a.Title, true
		}
		ask = cmp.Or(a.Questions[0].Text, a.Questions[0].Header, a.Title)
		if more := len(a.Questions) - 1; more > 0 {
			ask += fmt.Sprintf(" (+%d more)", more)
		}
		return ask, true
	}
	var input map[string]any
	_ = json.Unmarshal(a.Input, &input)
	for _, key := range []string{"command", "file_path", "path", "url", "pattern", "description"} {
		if v, ok := input[key].(string); ok && strings.TrimSpace(v) != "" {
			line := strings.Join(strings.Fields(v), " ")
			if strings.HasPrefix(line, strings.TrimSuffix(a.Title, "...")) {
				return line, false
			}
			if verb, ok := strings.CutSuffix(a.Title, path.Base(line)); ok {
				return verb + line, false
			}
			return a.Title + ": " + v, false
		}
	}
	return a.Title, false
}

// who is "Claude needs approval in web": the agent, what happened, where.
func who(agentKind, what, project string) string {
	name := agentKind
	if name != "" {
		name = strings.ToUpper(name[:1]) + name[1:]
	}
	s := strings.TrimSpace(name + " " + what)
	if project != "" {
		s += " in " + project
	}
	return s
}

// kindTurnEnd marks the alert that also has the app load the chat's reply.
const kindTurnEnd = "turn_end"

// TurnEnd is a turn that finished, failed or was stopped, as the app's own
// alert for it shows: the chat's title, the user's message, and the recap.
type TurnEnd struct {
	ChatID, Agent, Project string
	// CWD is the chat's folder, which names the project icon the phone shows.
	CWD string
	// RootCommit is the project's first commit, which groups its alerts
	// (projectGroup); empty for a folder.
	RootCommit string
	// Sender is the device that sent the turn, empty for none.
	Sender device.ID
	// Kind is finished, failed or stopped (chatlive's attention kinds).
	Kind string
	// Prompt is the chat's last user message; Title the chat's, for a turn
	// with none (a scheduled one).
	Prompt, Title  string
	Summary, Error string
	// Reply is the turn's rows as the phone saves them (Reply's JSON), or nil
	// for a turn whose rows weren't saved in time, or that ended otherwise.
	Reply json.RawMessage
}

// Reply is a finished turn's rows for the phone to save into the chat's
// file, so a tap opens on the reply with no fetch: the rows after the prompt
// as chats.messages answers them (chatwire.Page), with the cache and host
// version they join. Only a phone at pushseal.FeatureAlertReplies gets it,
// where the push still fits (Notifier.sealed); any other wakes to fetch.
type Reply struct {
	CacheEpoch  string `json:"cache_epoch"`
	HostVersion string `json:"host_version"`
	Page        any    `json:"page"`
}

// TurnEnded alerts the phone that sent the turn (pushSender), sealed as every
// alert is. An app that is open shows its in-app alert instead (`kind` turn_end).
func (n *Notifier) TurnEnded(ctx context.Context, t TurnEnd) {
	n.pushSender(ctx, t.Sender, t.note(n.hostID()))
}

// note is the alert: the chat's title, the user's message under it, and the
// recap, which a failed or stopped turn starts with Failed or Stopped.
func (t TurnEnd) note(hostID string) note {
	verb := cmp.Or(t.Kind, "finished") // finished, failed or stopped
	ended := who(t.Agent, verb, t.Project)
	title, prompt := oneLine(t.Title), oneLine(t.Prompt)
	if title == "" || sameText(title, prompt) {
		// A chat not yet titled is named by its message: show it once.
		title, prompt = cmp.Or(prompt, title, "Task "+verb), ""
	}
	body := cmp.Or(oneLine(t.Summary), oneLine(t.Error), ended)
	if verb != "finished" && body != ended {
		body = strings.ToUpper(verb[:1]) + verb[1:] + ": " + body
	}
	return note{
		title:    clip(title, 80),
		subtitle: clip(prompt, 120),
		body:     clip(body, 240),
		thread:   projectGroup(t.RootCommit, hostID, t.CWD, t.ChatID), collapse: "end:" + t.ChatID,
		// header is who ended where, for Android's line beside the app's name.
		fields: map[string]string{"host_id": hostID, "chat_id": t.ChatID, "kind": kindTurnEnd, "header": ended, "project": t.CWD},
		// The app fetches the chat's new rows, so a tap opens on the reply.
		wake:  true,
		reply: t.Reply,
	}
}

// projectGroup is the stack a chat's alerts join on the phone (iOS's
// thread-id, Android's group): one per project, so a project's chats share a
// stack while each keeps its own alert (collapse). A repository is named by
// its first commit, the same on every environment and every checkout; a
// folder by its path on this host; a chat with no folder by itself.
func projectGroup(rootCommit, hostID, cwd, chatID string) string {
	switch {
	case rootCommit != "":
		return "project:" + rootCommit
	case cwd != "":
		return "folder:" + hostID + ":" + cwd
	default:
		return chatID
	}
}

// sameText is whether a chat's title is its message, or the start of it (a
// title made from the message and cut short).
func sameText(title, prompt string) bool {
	t := strings.TrimSuffix(title, "…")
	return t != "" && strings.HasPrefix(prompt, t)
}

// Line is s on one line, cut to at most n characters: a title or body as an
// alert or a Live Activity shows it.
func Line(s string, n int) string { return clip(oneLine(s), n) }

// oneLine folds whitespace, so a multi-line message reads as one.
func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// clip cuts s to at most n characters, with an ellipsis.
func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

// pushPeer reports whether the phone had a grant and a key, so a delivery
// failure won't send a chat alert to other phones. APNs collapses alerts by
// ID, and Android replaces the notification using the ID in the data message.
// A quiet phone gets only a turn's end, and never counts as alerted.
func (n *Notifier) pushPeer(ctx context.Context, peer device.Peer, m note) bool {
	key := AlertKey(peer)
	if peer.Push == nil || key == nil {
		return false
	}
	quiet := peer.Push.Quiet
	if quiet && m.fields["kind"] != kindTurnEnd {
		return false
	}
	// An expired grant leaves chat alerts eligible for fallback.
	peer = Granted(peer, time.Now())
	if peer.Push == nil {
		n.log.Debug("push: grant expired, waiting for the phone to sign again", "device", peer.ID, "kind", "alert")
		return false
	}
	req := Request(peer, *peer.Push)
	if IsFCM(peer.Push) {
		req.Priority = 10
		if quiet {
			// Google slows an app whose high-priority messages show nothing.
			req.Priority = 5
		}
	} else {
		req.CollapseID = pushseal.CollapseID(key, m.collapse)
	}
	payload, err := n.sealed(peer, key, m)
	if err != nil {
		n.log.Error("push: could not seal", "device", peer.ID, "err", err)
		return !quiet
	}
	req.Payload = payload
	dead := Send(ctx, n.send, n.log, req)
	// The app registers a fresh token on its next launch.
	if dead {
		if err := n.store.ForgetPush(peer.ID, "", peer.Push.Token); err != nil {
			n.log.Warn("push: could not forget token", "device", peer.ID, "err", err)
		}
	}
	return !quiet
}

// pushLimit is what APNs takes in one push.
const pushLimit = 4096

// sealed is m sealed for peer, in its service's shape. A turn's end carries
// its reply to a phone that saves replies (pushseal.FeatureAlertReplies),
// when the push still fits in pushLimit; the alert goes alone otherwise.
func (n *Notifier) sealed(peer device.Peer, key []byte, m note) ([]byte, error) {
	host, at := n.hostID(), time.Now().UnixMilli()
	seal, sealWithReply := m.sealedAPNs, m.sealedAPNsWithReply
	if IsFCM(peer.Push) {
		seal, sealWithReply = m.sealedFCM, m.sealedFCMWithReply
	}
	if m.reply != nil && peer.SealKey(pushseal.FeatureAlertReplies) != nil {
		payload, err := sealWithReply(key, host, at)
		carried := err == nil && len(payload) <= pushLimit
		if release.IsDev() {
			n.log.Info("push: reply", "chat", m.thread, "carried", carried, "bytes", len(payload), "err", err)
		}
		if carried {
			return payload, nil
		}
	}
	return seal(key, host, at)
}

// Backoff is how long a push waits after failures rounds in a row failed:
// first, doubling up to most, so a phone the service keeps refusing can't spend
// the host's push budget.
func Backoff(failures int, first, most time.Duration) time.Duration {
	gap := first
	for range failures - 1 {
		if gap >= most {
			return most
		}
		gap *= 2
	}
	return min(gap, most)
}

// Granted hides targets the service would refuse. Keep the stored token so the
// phone can sign it again when its next hello shows a grant over three days old.
func Granted(peer device.Peer, now time.Time) device.Peer {
	current := func(target *device.PushTarget) *device.PushTarget {
		if target != nil && pushgate.GrantExpired(time.UnixMilli(target.GrantedAt), now) {
			return nil
		}
		return target
	}
	peer.Push = current(peer.Push)
	peer.PushToStart = current(peer.PushToStart)
	peer.Activity = current(peer.Activity)
	peer.StepsStart = current(peer.StepsStart)
	// The map belongs to the store. Copy only when a step grant has expired.
	cloned := false
	for key, target := range peer.Steps {
		if current(&target) != nil {
			continue
		}
		if !cloned {
			peer.Steps = maps.Clone(peer.Steps)
			cloned = true
		}
		delete(peer.Steps, key)
	}
	return peer
}

// Request addresses one of peer's tokens, carrying the grant the phone signed
// for this host; the service refuses a push without it.
func Request(peer device.Peer, target device.PushTarget) pushgate.PushRequest {
	return pushgate.PushRequest{
		Token: target.Token, Service: target.Service, Environment: target.Environment,
		Grant:     pushgate.PushGrant{Device: peer.ID, PublicKey: peer.Public, Signature: target.Grant, GrantedAt: target.GrantedAt},
		Integrity: target.Integrity,
	}
}

// IsFCM is a target Android's FCM delivers to, which takes data messages
// (Data) where APNs takes an `aps` body.
func IsFCM(target *device.PushTarget) bool {
	return target != nil && target.Service == device.PushFCM
}

// Data is an FCM data message's payload: a flat map of strings, with any
// other value as its JSON. The service hands it to FCM as the message's data.
func Data(fields map[string]any) []byte {
	data := make(map[string]string, len(fields))
	for k, v := range fields {
		switch v := v.(type) {
		case string:
			data[k] = v
		default:
			b, _ := json.Marshal(v)
			data[k] = string(b)
		}
	}
	body, _ := json.Marshal(data)
	return body
}
