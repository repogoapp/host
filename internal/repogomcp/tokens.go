package repogomcp

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/randhex"
	"github.com/repogoapp/host/internal/store"
	"github.com/repogoapp/host/tunnelwire"
)

// tokenPrefix and refreshPrefix mark a token in a config file or a leaked log.
const (
	tokenPrefix   = "rgm_"
	refreshPrefix = "rgr_"
)

const (
	// accessLifetime is how long an access token works: a leaked one dies
	// on its own within it.
	accessLifetime = time.Hour
	// refreshIdle is how long a refresh token waits unused; each trade
	// starts it again, so only an app left alone this long signs in again.
	refreshIdle = 60 * 24 * time.Hour
	// refreshRetry is how soon after a trade the traded refresh token may
	// come again as the same request sent twice: refused, but the app stays
	// signed in on the pair the first one got. A client that lost that reply
	// can't refresh again and signs in anew; its unused row ends at
	// refreshIdle. Later than this, it's a copy.
	refreshRetry = 30 * time.Second
	// touchEvery is how stale an app's last use may read, so a busy client
	// doesn't write state.db on every call.
	touchEvery = time.Minute
	// maxClientName is the most of an app's own name the phone shows.
	maxClientName = 64
)

var (
	// ErrTokensOff is a host whose user hasn't switched Connected Apps on.
	ErrTokensOff = errkind.New(errkind.Unavailable, "Connected Apps is off on this environment; turn it on in RepoGo, in Environment Settings")
	// errInvalidGrant is a refresh token that is unknown, expired or copied.
	errInvalidGrant = errkind.New(errkind.Denied, "the refresh token is unknown, expired or was already used")
)

// TokenStore keeps the signed-in apps: state.db's mcp_tokens.
type TokenStore interface {
	MCPTokens() ([]store.MCPToken, error)
	MCPTokenByHash(hash []byte) (store.MCPToken, bool, error)
	MCPTokenByRefresh(hash []byte) (store.MCPRefresh, bool, error)
	AddMCPToken(t store.MCPToken, secrets store.MCPSecrets) error
	RotateMCPToken(id string, secrets store.MCPSecrets, retired []byte, at int64) error
	TouchMCPToken(id string, at int64) error
	SetMCPTokenTools(id string, tools []string) error
	SetMCPTokenMode(id, mode string) error
	DeleteMCPToken(id string) error
}

// Tokens are the apps outside RepoGo signed in to its MCP server, each by a
// sign-in the phone approved (oauth.go), and the sign-ins under way. Only the
// tokens' hashes are kept.
type Tokens struct {
	store TokenStore
	// on reports whether outside apps may sign in and call: the user's
	// external_mcp option (hostoptions).
	on     func() bool
	events emit.Sink
	alerts AppAlerts
	// signedOut hears each app whose tokens went, however they went.
	signedOut func(app string)
	// hostID is this host's, for the phone's link to a sign-in.
	hostID func() string
	// url is the server's public address, which an app adds as an MCP server.
	url func() string
	// servesPlugin reports whether a plugin serves itself as an MCP server.
	servesPlugin func(plugin string) bool
	now          func() time.Time

	mu      sync.Mutex
	touched map[string]time.Time
	// signIns are sign-ins waiting on the phone or on their app, by id; a
	// restart ends them.
	signIns map[string]*SignIn
	// finished are the sign-ins let in, by id, kept a sign-in's wait so a
	// phone that missed SignInCompleted still learns it (SignInStatus).
	finished map[string]time.Time
	// refreshing makes each refresh token's trade happen once.
	refreshing sync.Mutex
}

type TokensConfig struct {
	Store TokenStore
	// On reports whether outside apps may sign in and call, read on each
	// request so switching it off refuses them at once; nil is never.
	On func() bool
	// Events tells the phones a sign-in finished (SignInCompleted), and
	// Alerts pushes them who got in or out; nil sends no alert.
	Events emit.Sink
	Alerts AppAlerts
	// HostID is this host's, for the phone's link to a sign-in.
	HostID func() string
	// URL is the server's public address, which an app adds as an MCP server.
	URL func() string
	// ServesPlugin reports whether a plugin serves itself as an MCP server.
	ServesPlugin func(plugin string) bool
	// SignedOut hears each app whose tokens went (a phone's revoke, a copied
	// refresh token, a sign-in undone), after the fact and off the lock, so
	// its chats' work can stop; nil hears nothing.
	SignedOut func(app string)
}

func NewTokens(cfg TokensConfig) *Tokens {
	if cfg.On == nil {
		cfg.On = func() bool { return false }
	}
	return &Tokens{
		store: cfg.Store, on: cfg.On, events: cfg.Events, alerts: cfg.Alerts, signedOut: cfg.SignedOut,
		hostID: cfg.HostID, url: cfg.URL, servesPlugin: cfg.ServesPlugin,
		now: time.Now, touched: map[string]time.Time{}, signIns: map[string]*SignIn{},
		finished: map[string]time.Time{},
	}
}

// pluginPrefix starts a scope, and a grant, naming one plugin.
const pluginPrefix = "plugin:"

// pluginScope is the scope of an app let in to plugin's own MCP server only;
// "" is everything.
func pluginScope(plugin string) string {
	if plugin == "" {
		return ""
	}
	return pluginPrefix + plugin
}

// ScopedPlugin is the plugin a scope is limited to; "" for everything.
func ScopedPlugin(scope string) string {
	plugin, _ := strings.CutPrefix(scope, pluginPrefix)
	return plugin
}

// On reports whether this host serves outside apps: the user switched it on.
func (t *Tokens) On() bool { return t.on() }

// URL is the address an app adds as an MCP server.
func (t *Tokens) URL() string { return t.url() }

// PluginURL is plugin's own MCP address; empty on a host that serves no
// outside apps.
func (t *Tokens) PluginURL(plugin string) string {
	if !t.On() || tunnelwire.ReservedPluginName(plugin) {
		return ""
	}
	return t.base() + tunnelwire.MCPPluginPath(plugin)
}

// createdToken is a new app's row and, once only, its first pair.
type createdToken struct {
	Token store.MCPToken
	Pair
}

// Pair is an access token, which works for accessLifetime, and the refresh
// token the app trades for the next pair.
type Pair struct {
	Access, Refresh string
}

// newPair makes a pair and the hashes kept for it.
func (t *Tokens) newPair() (Pair, store.MCPSecrets) {
	now := t.now()
	p := Pair{Access: randomSecret(tokenPrefix), Refresh: randomSecret(refreshPrefix)}
	return p, store.MCPSecrets{
		AccessHash: hashToken(p.Access), AccessExpiresAt: now.Add(accessLifetime).UnixMilli(),
		RefreshHash: hashToken(p.Refresh), RefreshExpiresAt: now.Add(refreshIdle).UnixMilli(),
	}
}

func randomSecret(prefix string) string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return prefix + base64.RawURLEncoding.EncodeToString(b)
}

// clientName is an app's own name as the phone shows it: trimmed, cut to
// maxClientName characters, and never empty.
func clientName(raw string) string {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "MCP client"
	}
	if utf8.RuneCountInString(name) > maxClientName {
		name = string([]rune(name)[:maxClientName])
	}
	return name
}

// permissionMode is the most an app's chats get; empty is the safest.
func permissionMode(mode agent.PermissionMode) (agent.PermissionMode, error) {
	switch mode {
	case "":
		return agent.PermissionApprovalRequired, nil
	case agent.PermissionApprovalRequired, agent.PermissionAutoAcceptEdits, agent.PermissionFullAccess:
		return mode, nil
	}
	return "", errkind.New(errkind.Invalid, "unknown permission_mode "+string(mode))
}

func (t *Tokens) List() ([]store.MCPToken, error) {
	if !t.On() {
		return nil, ErrTokensOff
	}
	return t.store.MCPTokens()
}

// create saves an app a sign-in let in, with its first pair, on the server
// scope names, allowed tools there. Its name and mode were checked when the
// sign-in started and when it was allowed.
func (t *Tokens) create(name string, mode agent.PermissionMode, scope string, tools []string) (createdToken, error) {
	pair, secrets := t.newPair()
	out := createdToken{
		Token: store.MCPToken{
			ID: randhex.New(8), Name: name, PermissionMode: string(mode), Scope: scope, Tools: tools,
			CreatedAt: t.now().UnixMilli(), ExpiresAt: secrets.AccessExpiresAt,
		},
		Pair: pair,
	}
	if err := t.store.AddMCPToken(out.Token, secrets); err != nil {
		return createdToken{}, err
	}
	return out, nil
}

// AppAlerts are the phones' pushes about apps outside RepoGo: one asking to
// sign in, one let in, one a phone signed out, one whose refresh token came
// back as a copy.
type AppAlerts interface {
	Asking(SignIn)
	Connected(Connected)
	Revoked(app string, by device.ID)
	Copied(app string)
}

// Revoke signs app id out for the phone by; its next call is refused, and the
// other phones hear.
func (t *Tokens) Revoke(id string, by device.ID) error {
	app, err := t.signOut(id)
	if err == nil && t.alerts != nil {
		t.alerts.Revoked(app, by)
	}
	return err
}

// signOut deletes app id's tokens and answers its name, saying nothing.
func (t *Tokens) signOut(id string) (string, error) {
	tok, err := t.get(id)
	if err != nil {
		return "", err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return tok.Name, t.revokeLocked(id)
}

func (t *Tokens) revokeLocked(id string) error {
	delete(t.touched, id)
	if err := t.store.DeleteMCPToken(id); err != nil {
		return err
	}
	if t.signedOut != nil {
		go t.signedOut(id)
	}
	return nil
}

// Check finds the app an access token belongs to. The lookup is by hash, so
// the stored value never meets the token and timing tells a guesser nothing.
func (t *Tokens) Check(access string) (store.MCPToken, bool) {
	if !t.On() || !strings.HasPrefix(access, tokenPrefix) {
		return store.MCPToken{}, false
	}
	tok, ok, err := t.store.MCPTokenByHash(hashToken(access))
	now := t.now()
	if err != nil || !ok || now.UnixMilli() >= tok.ExpiresAt {
		return store.MCPToken{}, false
	}
	t.mu.Lock()
	stale := now.Sub(t.touched[tok.ID]) >= touchEvery
	if stale {
		t.touched[tok.ID] = now
	}
	t.mu.Unlock()
	if stale && t.store.TouchMCPToken(tok.ID, now.UnixMilli()) == nil {
		tok.LastUsedAt = now.UnixMilli()
	}
	return tok, true
}

// Refresh trades a refresh token for the next pair, retiring it. A retired
// one never gets a pair: the latest, within refreshRetry of its trade, is
// refused as a request sent twice; any other is a copy, however many trades
// ago, and the app is signed out, both the copy's holder and the app itself.
// Only errInvalidGrant means the token is bad.
func (t *Tokens) Refresh(refresh string) (Pair, error) {
	if !t.On() {
		return Pair{}, ErrTokensOff
	}
	if !strings.HasPrefix(refresh, refreshPrefix) {
		return Pair{}, errInvalidGrant
	}
	t.refreshing.Lock()
	defer t.refreshing.Unlock()
	hash := hashToken(refresh)
	found, ok, err := t.store.MCPTokenByRefresh(hash)
	if err != nil {
		return Pair{}, err
	}
	if !ok {
		return Pair{}, errInvalidGrant
	}
	now := t.now()
	// The latest one retired, just now: the same request sent twice.
	if !found.Current && found.Latest && now.Sub(time.UnixMilli(found.RetiredAt)) <= refreshRetry {
		return Pair{}, errInvalidGrant
	}
	if !found.Current || now.UnixMilli() >= found.ExpiresAt {
		app, err := t.signOut(found.Token.ID)
		if err != nil {
			return Pair{}, err
		}
		// A copy is worth a push; a refresh token left unused too long isn't.
		if !found.Current && t.alerts != nil {
			t.alerts.Copied(app)
		}
		return Pair{}, errInvalidGrant
	}
	pair, secrets := t.newPair()
	if err := t.store.RotateMCPToken(found.Token.ID, secrets, hash, now.UnixMilli()); err != nil {
		return Pair{}, err
	}
	return pair, nil
}

func hashToken(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

// get is app id, refused when it isn't signed in.
func (t *Tokens) get(id string) (store.MCPToken, error) {
	list, err := t.List()
	if err != nil {
		return store.MCPToken{}, err
	}
	i := slices.IndexFunc(list, func(tok store.MCPToken) bool { return tok.ID == id })
	if i < 0 {
		return store.MCPToken{}, errkind.New(errkind.NotFound, "that app isn't signed in")
	}
	return list[i], nil
}

func (t *Tokens) setTools(id string, tools []string) error {
	if !t.On() {
		return ErrTokensOff
	}
	return t.store.SetMCPTokenTools(id, tools)
}

// SetMode changes the most a chat app id starts or messages may get, as its
// Allow picked. An app let in to one plugin starts no chats, so it keeps the
// strictest. The next call reads the new mode.
func (t *Tokens) SetMode(id string, mode agent.PermissionMode) (store.MCPToken, error) {
	if !t.On() {
		return store.MCPToken{}, ErrTokensOff
	}
	mode, err := permissionMode(mode)
	if err != nil {
		return store.MCPToken{}, err
	}
	tok, err := t.get(id)
	if err != nil {
		return store.MCPToken{}, err
	}
	if tok.Scope != "" {
		return store.MCPToken{}, errkind.New(errkind.Invalid, "an app let in to one plugin starts no chats")
	}
	if err := t.store.SetMCPTokenMode(id, string(mode)); err != nil {
		return store.MCPToken{}, err
	}
	tok.PermissionMode = string(mode)
	return tok, nil
}
