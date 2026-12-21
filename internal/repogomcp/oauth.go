package repogomcp

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/tunnelwire"
)

// The sign-in an MCP client such as Claude runs when it can't send a token:
// OAuth with PKCE, approved on a paired phone. Anyone can register a client
// under any name, so Allow proves nothing on its own: it shows a code the user
// types into the sign-in page, and only then is the token made, so only the
// page the user is looking at can finish.

const (
	// signInWait is how long a sign-in lasts from when it starts: the phone's
	// answer, the code typed into the page and the app's trade all fit in it.
	signInWait = 10 * time.Minute
	// maxSignIns and maxSignInsPerAddress keep a stranger from piling up
	// requests on the phone or crowding out the user's own.
	maxSignIns           = 20
	maxSignInsPerAddress = 3
	// maxConfirmTries ends a sign-in after that many wrong codes: a guess at
	// six digits then wins one time in 200,000.
	maxConfirmTries = 5
	clientPrefix    = "rgc_"
)

var (
	errNoSignIn = errkind.New(errkind.NotFound, "that sign-in has ended; start it again from the app")
	// errSignInsFull is a host with as many sign-ins waiting as it takes.
	errSignInsFull = errkind.New(errkind.Unavailable, "too many sign-ins are waiting; try again in a few minutes")
)

// SignIn is a client's request, waiting on the phone.
type SignIn struct {
	ID string
	// Client is the name the client registered, such as "Claude".
	Client string
	// RedirectHost is where its answer goes, which says who is asking better
	// than a name the client chose: claude.ai.
	RedirectHost string
	// Plugin is the one plugin the app asked for, from the server address it
	// signs in to; "" is everything on the environment.
	Plugin    string
	CreatedAt time.Time

	redirectURI, state, challenge string
	// address is the caller's, as the gateway saw it, for the per-address cap.
	address string
	// Set once the phone answers: approved with the mode its token gets and
	// the code the page must be given, or denied.
	answered, approved bool
	mode               agent.PermissionMode
	// tools is what the app may call once in (grants.go), picked with Allow,
	// and by the phone that tapped it.
	tools   []string
	by      device.ID
	confirm string
	tries   int
	// Set once the page gives the code: the token and the OAuth code it's
	// traded for.
	code, tokenID string
	pair          Pair
}

type oauthClient struct {
	Name      string   `json:"n"`
	Redirects []string `json:"r"`
}

// codeRedirect is where an allowed sign-in sends the browser: the app's
// address with the OAuth code.
func (s *SignIn) codeRedirect() string {
	return withQuery(s.redirectURI, url.Values{"code": {s.code}, "state": {s.state}})
}

// SignIns is every sign-in waiting on the phone, oldest first.
func (t *Tokens) SignIns() ([]SignIn, error) {
	if !t.On() {
		return nil, ErrTokensOff
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweepLocked()
	var out []SignIn
	for _, s := range t.signIns {
		if !s.answered {
			out = append(out, *s)
		}
	}
	slices.SortFunc(out, func(a, b SignIn) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out, nil
}

// signIn is sign-in id while it waits on the phone.
func (t *Tokens) signIn(id string) (SignIn, error) {
	if !t.On() {
		return SignIn{}, ErrTokensOff
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweepLocked()
	s := t.signIns[id]
	if s == nil || s.answered {
		return SignIn{}, errNoSignIn
	}
	return *s, nil
}

// ApproveSignIn allows a sign-in whose chats get at most mode and that may
// call tools, and answers the code the user types into its page; the token is
// made only then. Server.ApproveSignIn checks tools against what it offers.
func (t *Tokens) ApproveSignIn(id string, mode agent.PermissionMode, tools []string, by device.ID) (string, error) {
	if !t.On() {
		return "", ErrTokensOff
	}
	mode, err := permissionMode(mode)
	if err != nil {
		return "", err
	}
	answered := false
	// After the lock is released: every other device closes its Allow sheet.
	defer func() {
		if answered {
			t.events.All(SignInAnswered{ID: id, Allowed: true, By: string(by)})
		}
	}()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweepLocked()
	s := t.signIns[id]
	if s == nil || s.answered {
		return "", errNoSignIn
	}
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	// An app let in to one plugin starts no chats; the level only lets that
	// plugin's ask-first methods run unasked, so it's always the strictest.
	if s.Plugin != "" {
		mode = agent.PermissionApprovalRequired
	}
	s.answered, s.approved, s.mode, s.tools, s.by = true, true, mode, tools, by
	s.confirm = fmt.Sprintf("%06d", n.Int64())
	answered = true
	return s.confirm, nil
}

// DenySignIn tells sign-in id's app no while it still waits on Allow. An
// answer stands: closing one phone's sheet can't end a code another phone, or
// another sheet, is showing. A mistaken Allow ends with its code's wait, or
// by revoking the app once it's in.
// by is the device that declined, so the others close their sheets.
func (t *Tokens) DenySignIn(id string, by device.ID) error {
	if !t.On() {
		return ErrTokensOff
	}
	answered := false
	defer func() {
		if answered {
			t.events.All(SignInAnswered{ID: id, By: string(by)})
		}
	}()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweepLocked()
	s := t.signIns[id]
	if s == nil || s.answered {
		return errNoSignIn
	}
	s.answered = true
	answered = true
	return nil
}

// Connected is an app let in, for the phones' alert: its name, the one plugin
// it reaches ("" for the environment), what it may call (grants.go), and the
// phone that tapped Allow.
type Connected struct {
	App, Plugin string
	Tools       []string
	By          device.ID
}

// SignInStatus is where sign-in id stands, for a phone that may have missed
// SignInCompleted (it was in the background while the code was typed):
// "waiting" on Allow, "allowed" and waiting on its code, "completed" once
// the code let the app in, or "ended" for one declined, expired or unknown.
func (t *Tokens) SignInStatus(id string) (string, error) {
	if !t.On() {
		return "", ErrTokensOff
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sweepLocked()
	if _, ok := t.finished[id]; ok {
		return "completed", nil
	}
	switch s := t.signIns[id]; {
	case s == nil || (s.answered && !s.approved):
		return "ended", nil
	case s.approved:
		return "allowed", nil
	default:
		return "waiting", nil
	}
}

// SignInStarted tells every RepoGo client that sign-in ID is waiting on
// Allow, so whichever is open puts its sheet up.
type SignInStarted struct {
	ID string `json:"id"`
}

func (SignInStarted) Method() string { return "mcp.sign_in_started" }

// SignInCompleted tells every phone the sign-in ID was let in: the right code
// was typed into its page, so the sheet showing that code closes.
type SignInCompleted struct {
	ID string `json:"id"`
}

func (SignInCompleted) Method() string { return "mcp.sign_in_completed" }

// SignInAnswered tells every device that sign-in ID was allowed or declined,
// and by which device, so every other device closes its Allow sheet.
type SignInAnswered struct {
	ID      string `json:"id"`
	Allowed bool   `json:"allowed"`
	By      string `json:"by"`
}

func (SignInAnswered) Method() string { return "mcp.sign_in_answered" }

func init() {
	emit.Register(SignInStarted{})
	emit.Register(SignInCompleted{})
	emit.Register(SignInAnswered{})
}

// confirmSignIn takes the code typed into the page: right, it lets the app
// in, tells the phones, and answers where to send the browser; wrong too
// often, it ends. The lock is held throughout, so two posts of the right code
// let it in once; the phones hear after it's released.
func (t *Tokens) confirmSignIn(id, typed string) (redirect string, problem string) {
	var completed *Connected
	defer func() {
		if completed != nil {
			t.events.All(SignInCompleted{ID: id})
			if t.alerts != nil {
				t.alerts.Connected(*completed)
			}
		}
	}()
	t.mu.Lock()
	defer t.mu.Unlock()
	// One past its wait ends here, not after a token is made for it.
	t.sweepLocked()
	s := t.signIns[id]
	if s == nil || !s.approved {
		return "", "This sign-in has ended. Start it again from the app you're connecting."
	}
	if s.code != "" {
		return s.codeRedirect(), ""
	}
	typed = strings.ReplaceAll(strings.TrimSpace(typed), " ", "")
	if subtle.ConstantTimeCompare([]byte(typed), []byte(s.confirm)) != 1 {
		s.tries++
		if s.tries >= maxConfirmTries {
			delete(t.signIns, id)
			return "", "Too many wrong codes. Start the sign-in again from the app you're connecting."
		}
		return "", "That code doesn't match. Check the code RepoGo showed when you tapped Allow."
	}
	made, err := t.create(s.Client, s.mode, pluginScope(s.Plugin), s.tools)
	if err != nil {
		return "", "RepoGo couldn't finish the sign-in. Start it again from the app you're connecting."
	}
	s.code, s.pair, s.tokenID = randomHex(32), made.Pair, made.Token.ID
	t.finished[id] = t.now()
	completed = &Connected{App: s.Client, Plugin: s.Plugin, Tools: s.tools, By: s.by}
	return s.codeRedirect(), ""
}

// sweepLocked drops sign-ins past their wait, signing out an app let in
// that never came for its tokens.
func (t *Tokens) sweepLocked() {
	for id, at := range t.finished {
		if t.now().Sub(at) > signInWait {
			delete(t.finished, id)
		}
	}
	for id, s := range t.signIns {
		if t.now().Sub(s.CreatedAt) <= signInWait {
			continue
		}
		delete(t.signIns, id)
		if s.tokenID != "" {
			_ = t.revokeLocked(s.tokenID)
		}
	}
}

// makeRoomLocked reports whether a sign-in from address may start: under its
// address's cap, and with room, made by ending the oldest one still waiting
// on the phone, so a stranger's pile never blocks the user's newest. Only
// sign-ins still waiting count against the cap: one the phone allowed or
// declined stays for its page to read, and shouldn't lock out the next.
func (t *Tokens) makeRoomLocked(address string) bool {
	var mine int
	var oldest *SignIn
	for _, s := range t.signIns {
		if s.address == address && !s.answered {
			mine++
		}
		if !s.answered && (oldest == nil || s.CreatedAt.Before(oldest.CreatedAt)) {
			oldest = s
		}
	}
	if mine >= maxSignInsPerAddress {
		return false
	}
	if len(t.signIns) < maxSignIns {
		return true
	}
	if oldest == nil {
		return false
	}
	delete(t.signIns, oldest.ID)
	return true
}

// base is the server's public origin, https://h-<host id>.repogo.dev.
func (t *Tokens) base() string { return strings.TrimSuffix(t.url(), Path) }

// resourceMetadataURL is where an app finds the sign-in for the server at
// path: RepoGo's own or a plugin's.
func (t *Tokens) resourceMetadataURL(path string) string {
	return t.base() + tunnelwire.ResourceMetadataPath + path
}

// unauthorized refuses a call to the server at path: where an app that
// can't send a token finds the sign-in, and for one that sent an expired or
// wrong one, that it should refresh or sign in again.
func (t *Tokens) unauthorized(w http.ResponseWriter, path, sent string) {
	challenge := `Bearer resource_metadata="` + t.resourceMetadataURL(path) + `"`
	if sent != "" {
		challenge += `, error="invalid_token"`
	}
	w.Header().Set("WWW-Authenticate", challenge)
	http.Error(w, "unauthorized", http.StatusUnauthorized)
}

// resourcePlugin is the plugin a server address names, as an app sends it
// in `resource` (RFC 8707): "" for RepoGo's own, and false for an address
// this environment doesn't serve, or none.
func (t *Tokens) resourcePlugin(resource string) (string, bool) {
	// Required, as MCP has clients send it: read as "everything" when left
	// out, an app pointed at one plugin would ask for the whole environment.
	if resource == t.url() {
		return "", true
	}
	path, ok := strings.CutPrefix(resource, t.base())
	plugin, isPlugin := tunnelwire.MCPPluginOf(path)
	return plugin, ok && isPlugin && t.servesPlugin(plugin)
}

// ServeOAuth answers the sign-in's paths (tunnelwire.IsOAuthPath).
func (t *Tokens) ServeOAuth(w http.ResponseWriter, r *http.Request) {
	if !t.On() {
		http.NotFound(w, r)
		return
	}
	if path, ok := strings.CutPrefix(r.URL.Path, tunnelwire.ResourceMetadataPath); ok {
		t.resourceMetadata(w, r, path)
		return
	}
	switch r.URL.Path {
	case tunnelwire.AuthServerMetadataPath:
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer":                                t.base(),
			"authorization_endpoint":                t.base() + tunnelwire.OAuthAuthorizePath,
			"token_endpoint":                        t.base() + tunnelwire.OAuthTokenPath,
			"registration_endpoint":                 t.base() + tunnelwire.OAuthRegisterPath,
			"response_types_supported":              []string{"code"},
			"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported":      []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"none"},
		})
	case tunnelwire.OAuthRegisterPath:
		t.register(w, r)
	case tunnelwire.OAuthAuthorizePath:
		t.authorize(w, r)
	case tunnelwire.OAuthStatusPath:
		// The page polls with GET and posts the typed code to the same path.
		if r.Method == http.MethodPost {
			t.confirm(w, r)
		} else {
			t.status(w, r)
		}
	case tunnelwire.OAuthTokenPath:
		t.token(w, r)
	default:
		http.NotFound(w, r)
	}
}

// resourceMetadata describes the server at path: RepoGo's own (path empty or
// MCPPath) or a plugin's that serves itself.
func (t *Tokens) resourceMetadata(w http.ResponseWriter, r *http.Request, path string) {
	resource := t.url()
	if plugin, ok := tunnelwire.MCPPluginOf(path); ok && t.servesPlugin(plugin) {
		resource = t.PluginURL(plugin)
	} else if path != "" && path != tunnelwire.MCPPath {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"resource": resource, "authorization_servers": []string{t.base()},
		"bearer_methods_supported": []string{"header"},
	})
}

func (t *Tokens) register(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, oauthError("invalid_request", "POST only"))
		return
	}
	var in struct {
		Name      string   `json:"client_name"`
		Redirects []string `json:"redirect_uris"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, oauthError("invalid_client_metadata", "not JSON"))
		return
	}
	in.Name = clientName(in.Name)
	if len(in.Redirects) == 0 || len(in.Redirects) > 8 {
		writeJSON(w, http.StatusBadRequest, oauthError("invalid_redirect_uri", "one to eight redirect_uris"))
		return
	}
	for _, u := range in.Redirects {
		if !redirectAllowed(u) {
			writeJSON(w, http.StatusBadRequest, oauthError("invalid_redirect_uri", u+" must be https, or http on this machine's loopback"))
			return
		}
	}
	b, _ := json.Marshal(oauthClient{Name: in.Name, Redirects: in.Redirects})
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id": clientPrefix + base64.RawURLEncoding.EncodeToString(b), "client_name": in.Name,
		"redirect_uris": in.Redirects, "token_endpoint_auth_method": "none",
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
	})
}

// redirectAllowed is https anywhere, or http to a loopback address, where a
// command-line client such as Claude Code listens for its answer.
func redirectAllowed(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Fragment != "" || u.User != nil {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		host := u.Hostname()
		return host == "localhost" || host == "127.0.0.1" || host == "::1"
	}
	return false
}

func decodeClient(id string) (oauthClient, bool) {
	raw, ok := strings.CutPrefix(id, clientPrefix)
	if !ok {
		return oauthClient{}, false
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	var c oauthClient
	if err != nil || json.Unmarshal(b, &c) != nil || len(c.Redirects) == 0 {
		return oauthClient{}, false
	}
	// Anyone can make an id, so its name gets the rules register applies.
	c.Name = clientName(c.Name)
	return c, true
}

func (t *Tokens) authorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	client, ok := decodeClient(q.Get("client_id"))
	redirect := q.Get("redirect_uri")
	if redirect == "" && ok && len(client.Redirects) == 1 {
		redirect = client.Redirects[0]
	}
	// Without a client and an address it registered, there is nowhere safe
	// to send an error; the page says it instead.
	if !ok || !slices.Contains(client.Redirects, redirect) || !redirectAllowed(redirect) {
		signInPage(w, http.StatusBadRequest, pageData{Problem: "This sign-in link isn't valid. Start again from the app you're connecting."})
		return
	}
	// A page, not a redirect: a client id is anyone's to make, so sending the
	// browser to its address would let a link bounce through this one.
	if q.Get("response_type") != "code" || q.Get("code_challenge") == "" || q.Get("code_challenge_method") != "S256" {
		signInPage(w, http.StatusBadRequest, pageData{Problem: "This sign-in link is missing what RepoGo needs. Start again from the app you're connecting."})
		return
	}
	plugin, served := t.resourcePlugin(q.Get("resource"))
	if q.Get("resource") == "" {
		signInPage(w, http.StatusBadRequest, pageData{Problem: "This app didn't say which address it's signing in to, so RepoGo can't tell what it would reach. Update the app, or add the address again."})
		return
	}
	if !served {
		signInPage(w, http.StatusBadRequest, pageData{Problem: "This sign-in is for an address this environment doesn't serve. Check the address you added."})
		return
	}
	u, _ := url.Parse(redirect)
	s := &SignIn{
		ID: randomHex(16), Client: client.Name, RedirectHost: u.Hostname(), Plugin: plugin, CreatedAt: t.now(),
		redirectURI: redirect, state: q.Get("state"), challenge: q.Get("code_challenge"),
		// Set by Fly's proxy, which ends TLS for the gateway today; a gateway
		// off Fly must take it from the connection instead.
		address: r.Header.Get("Fly-Client-IP"),
	}
	t.mu.Lock()
	t.sweepLocked()
	full := !t.makeRoomLocked(s.address)
	if !full {
		t.signIns[s.ID] = s
	}
	t.mu.Unlock()
	if full {
		signInPage(w, http.StatusTooManyRequests, pageData{Problem: errSignInsFull.Error()})
		return
	}
	// The page may be on a computer, where its Open RepoGo link reaches no
	// phone: every open RepoGo client hears it now, and the phones get a push.
	t.events.All(SignInStarted{ID: s.ID})
	if t.alerts != nil {
		t.alerts.Asking(*s)
	}
	signInPage(w, http.StatusOK, pageData{
		Client: client.Name, RedirectHost: s.RedirectHost, ID: s.ID,
		AppLink: template.URL("repogo://mcp-sign-in?" + url.Values{"host": {t.hostID()}, "request": {s.ID}}.Encode()),
	})
}

// confirm takes the code the user typed into the page: where to send the
// browser, or the problem to show.
func (t *Tokens) confirm(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code string `json:"code"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&in)
	redirect, problem := t.confirmSignIn(r.URL.Query().Get("request"), in.Code)
	if problem != "" {
		writeJSON(w, http.StatusOK, map[string]any{"status": "problem", "problem": problem})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": "approved", "redirect": redirect})
}

// status is what the sign-in page polls: once the phone answers, whether to
// ask for the code, or where to send the browser with the refusal.
func (t *Tokens) status(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("request")
	t.mu.Lock()
	t.sweepLocked()
	s := t.signIns[id]
	var out map[string]any
	switch {
	case s == nil:
		out = map[string]any{"status": "expired"}
	case !s.answered:
		out = map[string]any{"status": "pending"}
	case s.approved && s.code == "":
		// Allowed on the phone; the page asks for the code it showed.
		out = map[string]any{"status": "confirm"}
	case s.approved:
		out = map[string]any{"status": "approved", "redirect": s.codeRedirect()}
	default:
		out = map[string]any{"status": "denied", "redirect": withQuery(s.redirectURI, url.Values{
			"error": {"access_denied"}, "error_description": {"Declined in RepoGo"}, "state": {s.state},
		})}
	}
	t.mu.Unlock()
	writeJSON(w, http.StatusOK, out)
}

// token answers both grants: a sign-in's code for the first pair, or a
// refresh token for the next.
func (t *Tokens) token(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, oauthError("invalid_request", "POST only"))
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, oauthError("invalid_request", "not a form"))
		return
	}
	switch r.PostForm.Get("grant_type") {
	case "authorization_code":
		t.codeGrant(w, r)
	case "refresh_token":
		pair, err := t.Refresh(r.PostForm.Get("refresh_token"))
		switch {
		case errors.Is(err, errInvalidGrant):
			writeJSON(w, http.StatusBadRequest, oauthError("invalid_grant", err.Error()))
		case err != nil:
			// Not the token's fault: the app keeps it and tries again.
			writeJSON(w, http.StatusInternalServerError, oauthError("server_error", "try again"))
		default:
			writePair(w, pair)
		}
	default:
		writeJSON(w, http.StatusBadRequest, oauthError("unsupported_grant_type", "authorization_code or refresh_token"))
	}
}

// writePair answers a grant with a pair, as OAuth's token response.
func writePair(w http.ResponseWriter, p Pair) {
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": p.Access, "token_type": "Bearer", "refresh_token": p.Refresh,
		"expires_in": int(accessLifetime.Seconds()),
	})
}

// codeGrant trades a code for the first pair, once, for the client that
// proves it started the sign-in (PKCE).
func (t *Tokens) codeGrant(w http.ResponseWriter, r *http.Request) {
	code, verifier := r.PostForm.Get("code"), r.PostForm.Get("code_verifier")
	t.mu.Lock()
	t.sweepLocked()
	var found *SignIn
	for _, s := range t.signIns {
		if s.code != "" && subtle.ConstantTimeCompare([]byte(s.code), []byte(code)) == 1 {
			found = s
			break
		}
	}
	if found != nil {
		// One try: a wrong verifier ends the sign-in too.
		delete(t.signIns, found.ID)
	}
	t.mu.Unlock()
	sum := sha256.Sum256([]byte(verifier))
	ok := found != nil && verifier != "" &&
		subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(found.challenge)) == 1 &&
		(r.PostForm.Get("redirect_uri") == "" || r.PostForm.Get("redirect_uri") == found.redirectURI)
	if !ok {
		if found != nil {
			_, _ = t.signOut(found.tokenID)
			// Its status no longer says completed: the app never got in.
			t.mu.Lock()
			delete(t.finished, found.ID)
			t.mu.Unlock()
		}
		writeJSON(w, http.StatusBadRequest, oauthError("invalid_grant", "the code is unknown, used, expired or doesn't match"))
		return
	}
	writePair(w, found.pair)
}

func oauthError(code, description string) map[string]string {
	return map[string]string{"error": code, "error_description": description}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func withQuery(raw string, add url.Values) string {
	u, err := url.Parse(raw)
	if err != nil {
		return raw
	}
	q := u.Query()
	for k, v := range add {
		if len(v) > 0 && v[0] != "" {
			q[k] = v
		}
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

type pageData struct {
	Client, RedirectHost, ID, Problem string
	// AppLink is built here from hex ids, so its repogo: scheme is safe to link.
	AppLink template.URL
}

func signInPage(w http.ResponseWriter, status int, d pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Frame-Options", "DENY")
	w.WriteHeader(status)
	_ = signInTemplate.Execute(w, d)
}

var signInTemplate = template.Must(template.New("signin").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Sign in with RepoGo</title>
<style>
:root{color-scheme:dark}
body{margin:0;min-height:100vh;display:flex;align-items:center;justify-content:center;background:#000;color:#fff;
font:17px -apple-system,BlinkMacSystemFont,"Inter",sans-serif}
main{max-width:360px;padding:32px 24px;text-align:center}
h1{font-size:22px;font-weight:600;margin:0 0 12px}
p{color:#9a9a9f;line-height:1.45;margin:0 0 24px}
.button{display:block;width:100%;box-sizing:border-box;padding:15px;border:0;border-radius:999px;background:#fff;color:#000;
text-decoration:none;font-family:inherit;font-size:17px;font-weight:600;cursor:pointer}
#code{display:block;width:100%;box-sizing:border-box;margin:0 0 16px;padding:14px;border:1px solid #333;border-radius:14px;
background:#111;color:#fff;font:600 28px ui-monospace,monospace;letter-spacing:8px;text-align:center}
.secondary{background:#1c1c1e;color:#fff;margin:0 0 12px}
#problem{color:#ff9f0a;margin-top:16px}
#state{margin-top:20px;font-size:15px}
</style></head><body><main>
{{if .Problem}}
<h1>Can't sign in</h1><p>{{.Problem}}</p>
{{else}}
<h1>Allow {{.Client}}?</h1>
<p>{{.Client}} ({{.RedirectHost}}) wants to use RepoGo on this environment. Approve it in the RepoGo app, under Connected Apps, then paste or type the code it shows here.</p>
<div id="ask"><a class="button" href="{{.AppLink}}">Open RepoGo</a>
<p id="state">Waiting for you to approve…</p></div>
<form id="confirm" hidden>
<input id="code" inputmode="numeric" autocomplete="one-time-code" maxlength="7" placeholder="000000" aria-label="Code from RepoGo">
<button class="button secondary" id="paste" type="button" hidden>Paste Code</button>
<button class="button" type="submit">Continue</button>
<p id="problem"></p>
</form>
<script>
const id = {{.ID}};
async function poll() {
  try {
    const r = await fetch("/oauth/status?request=" + encodeURIComponent(id), {cache: "no-store"});
    const s = await r.json();
    if (s.redirect) { location.replace(s.redirect); return; }
    if (s.status === "confirm") {
      document.getElementById("ask").hidden = true;
      document.getElementById("confirm").hidden = false;
      document.getElementById("code").focus();
      return;
    }
    if (s.status === "expired") { document.getElementById("state").textContent = "This sign-in ended. Start it again from the app you're connecting."; return; }
  } catch (e) {}
  setTimeout(poll, 1500);
}
poll();
const form = document.getElementById("confirm");
const field = document.getElementById("code");
const digits = (text) => text.replace(/\D/g, "");
let sending = false;
// Sends the code once: on Continue, and on its own once six digits are in.
async function send() {
  if (sending) return;
  sending = true;
  const problem = document.getElementById("problem");
  try {
    const r = await fetch("/oauth/status?request=" + encodeURIComponent(id), {
      method: "POST", headers: {"Content-Type": "application/json"},
      body: JSON.stringify({code: digits(field.value)}),
    });
    const s = await r.json();
    if (s.redirect) { location.replace(s.redirect); return; }
    problem.textContent = s.problem || "That didn't work. Try again.";
    field.select();
  } catch (err) { problem.textContent = "Couldn't reach RepoGo. Try again."; }
  sending = false;
}
form.addEventListener("submit", (e) => { e.preventDefault(); send(); });
field.addEventListener("input", () => { if (digits(field.value).length === 6) send(); });
// The browser asks before it hands the clipboard over; one that can't read it shows no button.
const paste = document.getElementById("paste");
if (navigator.clipboard && navigator.clipboard.readText) {
  paste.hidden = false;
  paste.addEventListener("click", async () => {
    try {
      field.value = digits(await navigator.clipboard.readText()).slice(0, 6);
      if (field.value.length === 6) send(); else field.focus();
    } catch (err) { field.focus(); }
  });
}
</script>
{{end}}
</main></body></html>`))
