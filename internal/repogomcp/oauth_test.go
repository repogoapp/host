package repogomcp

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/emit/emittest"
	"github.com/repogoapp/host/internal/store"
)

const testHost = "0123456789abcdef0123456789abcdef"

func oauthTokens() *Tokens {
	return testTokens(true)
}

func oauthDo(t *testing.T, tokens *Tokens, method, target string, body string, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	tokens.ServeOAuth(rec, req)
	return rec
}

func register(t *testing.T, tokens *Tokens, redirect string) string {
	t.Helper()
	rec := oauthDo(t, tokens, http.MethodPost, "/oauth/register",
		`{"client_name":"Claude","redirect_uris":["`+redirect+`"]}`, "application/json")
	var out struct {
		ClientID string `json:"client_id"`
	}
	if rec.Code != http.StatusCreated || json.Unmarshal(rec.Body.Bytes(), &out) != nil || out.ClientID == "" {
		t.Fatalf("register answered %d %s", rec.Code, rec.Body.String())
	}
	return out.ClientID
}

// startSignIn opens the sign-in page and answers the verifier and the sign-in's id.
func startSignIn(t *testing.T, tokens *Tokens, client, redirect string) (verifier, id string) {
	t.Helper()
	verifier = "a-verifier-long-enough-to-count-for-pkce-0123456789"
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type": {"code"}, "client_id": {client}, "redirect_uri": {redirect}, "state": {"st"},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}, "resource": {tokens.URL()},
	}
	rec := oauthDo(t, tokens, http.MethodGet, "/oauth/authorize?"+q.Encode(), "", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "repogo://mcp-sign-in?host="+testHost) {
		t.Fatalf("authorize answered %d %s", rec.Code, rec.Body.String())
	}
	waiting := waiting(t, tokens)
	if len(waiting) != 1 || waiting[0].Client != "Claude" || waiting[0].RedirectHost != "claude.ai" {
		t.Fatalf("waiting %+v", waiting)
	}
	return verifier, waiting[0].ID
}

// confirm types code into the sign-in page, as the user does.
func confirm(t *testing.T, tokens *Tokens, id, code string) (string, string) {
	t.Helper()
	var s struct{ Status, Redirect string }
	rec := oauthDo(t, tokens, http.MethodPost, "/oauth/status?request="+id, `{"code":"`+code+`"}`, "application/json")
	_ = json.Unmarshal(rec.Body.Bytes(), &s)
	return s.Status, s.Redirect
}

// approveWithCode allows a sign-in on the phone and types its code into the page,
// answering where the page sends the browser.
func approveWithCode(t *testing.T, tokens *Tokens, id string, mode agent.PermissionMode) string {
	t.Helper()
	code, err := tokens.ApproveSignIn(id, mode, everything, "phone-1")
	if err != nil || len(code) != 6 {
		t.Fatalf("approve: %q %v", code, err)
	}
	if st, to := status(t, tokens, id); st != "confirm" || to != "" {
		t.Fatalf("before the code the page saw %s %s", st, to)
	}
	st, to := confirm(t, tokens, id, code)
	if st != "approved" {
		t.Fatalf("confirm %s", st)
	}
	return to
}

func status(t *testing.T, tokens *Tokens, id string) (string, string) {
	t.Helper()
	var s struct{ Status, Redirect string }
	_ = json.Unmarshal(oauthDo(t, tokens, http.MethodGet, "/oauth/status?request="+id, "", "").Body.Bytes(), &s)
	return s.Status, s.Redirect
}

func TestOAuthDiscovery(t *testing.T) {
	tokens := oauthTokens()
	base := "https://h-" + testHost + ".repogo.dev"
	var resource struct {
		Resource string   `json:"resource"`
		Servers  []string `json:"authorization_servers"`
	}
	_ = json.Unmarshal(oauthDo(t, tokens, http.MethodGet, "/.well-known/oauth-protected-resource"+Path, "", "").Body.Bytes(), &resource)
	if resource.Resource != base+Path || len(resource.Servers) != 1 || resource.Servers[0] != base {
		t.Fatalf("resource %+v", resource)
	}
	var server map[string]any
	_ = json.Unmarshal(oauthDo(t, tokens, http.MethodGet, "/.well-known/oauth-authorization-server", "", "").Body.Bytes(), &server)
	if server["issuer"] != base || server["token_endpoint"] != base+"/oauth/token" {
		t.Fatalf("server %+v", server)
	}
	if tokens.resourceMetadataURL(Path) != base+"/.well-known/oauth-protected-resource"+Path {
		t.Fatal(tokens.resourceMetadataURL(Path))
	}
}

// Register, approve on the phone, follow the page's redirect, trade the code:
// the token works, and the code works once.
func TestOAuthApprovedSignInGivesAToken(t *testing.T) {
	tokens := oauthTokens()
	redirect := "https://claude.ai/api/mcp/auth_callback"
	client := register(t, tokens, redirect)
	verifier, id := startSignIn(t, tokens, client, redirect)
	if st, _ := status(t, tokens, id); st != "pending" {
		t.Fatalf("status %s", st)
	}
	to := approveWithCode(t, tokens, id, agent.PermissionAutoAcceptEdits)
	if len(waiting(t, tokens)) != 0 {
		t.Fatal("an answered sign-in still waits")
	}
	back, _ := url.Parse(to)
	if !strings.HasPrefix(to, redirect+"?") || back.Query().Get("state") != "st" {
		t.Fatalf("redirect %s", to)
	}
	form := url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "code_verifier": {verifier}, "redirect_uri": {redirect}}
	rec := oauthDo(t, tokens, http.MethodPost, "/oauth/token", form.Encode(), "application/x-www-form-urlencoded")
	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	tok, ok := tokens.Check(out.AccessToken)
	if rec.Code != http.StatusOK || !ok || tok.Name != "Claude" || tok.PermissionMode != string(agent.PermissionAutoAcceptEdits) ||
		out.RefreshToken == "" || out.ExpiresIn <= 0 || out.ExpiresIn > int(accessLifetime.Seconds()) {
		t.Fatalf("token answered %d %s", rec.Code, rec.Body.String())
	}
	// The refresh grant, as the app sends it once the hour is up.
	refresh := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {out.RefreshToken}}
	rec = oauthDo(t, tokens, http.MethodPost, "/oauth/token", refresh.Encode(), "application/x-www-form-urlencoded")
	var next struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &next)
	if _, ok := tokens.Check(next.AccessToken); rec.Code != http.StatusOK || !ok || next.RefreshToken == out.RefreshToken {
		t.Fatalf("refresh answered %d %s", rec.Code, rec.Body.String())
	}
	if rec := oauthDo(t, tokens, http.MethodPost, "/oauth/token", form.Encode(), "application/x-www-form-urlencoded"); rec.Code != http.StatusBadRequest {
		t.Fatalf("a second trade answered %d", rec.Code)
	}
}

// A code with the wrong verifier gets nothing, and its token is revoked.
func TestOAuthWrongVerifierRevokes(t *testing.T) {
	tokens := oauthTokens()
	redirect := "https://claude.ai/api/mcp/auth_callback"
	_, id := startSignIn(t, tokens, register(t, tokens, redirect), redirect)
	back, _ := url.Parse(approveWithCode(t, tokens, id, ""))
	form := url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "code_verifier": {"guess"}}
	if rec := oauthDo(t, tokens, http.MethodPost, "/oauth/token", form.Encode(), "application/x-www-form-urlencoded"); rec.Code != http.StatusBadRequest {
		t.Fatalf("a wrong verifier answered %d", rec.Code)
	}
	if signedIn(tokens) {
		t.Fatal("the unclaimed token survived")
	}
}

func TestOAuthDeniedSignIn(t *testing.T) {
	tokens := oauthTokens()
	redirect := "https://claude.ai/api/mcp/auth_callback"
	_, id := startSignIn(t, tokens, register(t, tokens, redirect), redirect)
	if err := tokens.DenySignIn(id, "phone-1"); err != nil {
		t.Fatal(err)
	}
	st, to := status(t, tokens, id)
	if st != "denied" || !strings.Contains(to, "error=access_denied") || signedIn(tokens) {
		t.Fatalf("status %s %s", st, to)
	}
	if _, err := tokens.ApproveSignIn(id, "", everything, "phone-1"); err == nil {
		t.Fatal("a denied sign-in was approved")
	}
}

func TestOAuthRefusesUnsafeRedirects(t *testing.T) {
	tokens := oauthTokens()
	for _, bad := range []string{"http://evil.example/cb", "javascript:alert(1)", "https://u:p@claude.ai/cb"} {
		rec := oauthDo(t, tokens, http.MethodPost, "/oauth/register", `{"client_name":"x","redirect_uris":["`+bad+`"]}`, "application/json")
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s registered: %d", bad, rec.Code)
		}
	}
	// A redirect the client didn't register is never sent a code.
	client := register(t, tokens, "https://claude.ai/api/mcp/auth_callback")
	q := url.Values{"response_type": {"code"}, "client_id": {client}, "redirect_uri": {"https://evil.example/cb"},
		"code_challenge": {"x"}, "code_challenge_method": {"S256"}, "resource": {tokens.URL()}}
	if rec := oauthDo(t, tokens, http.MethodGet, "/oauth/authorize?"+q.Encode(), "", ""); rec.Code != http.StatusBadRequest || len(waiting(t, tokens)) != 0 {
		t.Fatalf("an unregistered redirect answered %d", rec.Code)
	}
	// A registered address with a bad request gets a page, never a redirect,
	// so a link can't bounce through this address to any site.
	evil := register(t, tokens, "https://evil.example/cb")
	q = url.Values{"client_id": {evil}, "redirect_uri": {"https://evil.example/cb"}}
	if rec := oauthDo(t, tokens, http.MethodGet, "/oauth/authorize?"+q.Encode(), "", ""); rec.Code != http.StatusBadRequest || rec.Header().Get("Location") != "" {
		t.Fatalf("a bad request answered %d to %q", rec.Code, rec.Header().Get("Location"))
	}
	if !redirectAllowed("http://127.0.0.1:5173/callback") || !redirectAllowed("http://localhost:3000/cb") {
		t.Fatal("a loopback redirect for a command-line client was refused")
	}
}

func TestOAuthOffOnARelease(t *testing.T) {
	off := testTokens(false)
	if rec := oauthDo(t, off, http.MethodGet, "/.well-known/oauth-authorization-server", "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("a release answered %d", rec.Code)
	}
}

// A stranger who started the sign-in and holds its id gets nothing once the
// user allows it: the page needs the code the phone showed, and wrong codes
// end the sign-in.
func TestOAuthApprovalNeedsTheCode(t *testing.T) {
	tokens := oauthTokens()
	redirect := "https://claude.ai/api/mcp/auth_callback"
	_, id := startSignIn(t, tokens, register(t, tokens, redirect), redirect)
	code, err := tokens.ApproveSignIn(id, "", everything, "phone-1")
	if err != nil {
		t.Fatal(err)
	}
	if st, to := status(t, tokens, id); st != "confirm" || to != "" {
		t.Fatalf("status gave %s %s", st, to)
	}
	wrong := "000000"
	if code == wrong {
		wrong = "111111"
	}
	for i := 0; i < maxConfirmTries; i++ {
		if st, to := confirm(t, tokens, id, wrong); st != "problem" || to != "" {
			t.Fatalf("a wrong code gave %s %s", st, to)
		}
	}
	if st, _ := confirm(t, tokens, id, code); st != "problem" {
		t.Fatal("the right code still worked after too many wrong ones")
	}
	if signedIn(tokens) {
		t.Fatal("a token was made")
	}
}

// One address can't hold more than its share, and a full host makes room by
// ending the oldest sign-in still waiting.
func TestOAuthSignInSlots(t *testing.T) {
	tokens := oauthTokens()
	redirect := "https://claude.ai/api/mcp/auth_callback"
	client := register(t, tokens, redirect)
	start := func(address string) int {
		req := httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+url.Values{
			"response_type": {"code"}, "client_id": {client}, "redirect_uri": {redirect},
			"code_challenge": {"x"}, "code_challenge_method": {"S256"}, "resource": {tokens.URL()},
		}.Encode(), nil)
		req.Header.Set("Fly-Client-IP", address)
		rec := httptest.NewRecorder()
		tokens.ServeOAuth(rec, req)
		return rec.Code
	}
	for i := 0; i < maxSignInsPerAddress; i++ {
		if code := start("203.0.113.1"); code != http.StatusOK {
			t.Fatalf("sign-in %d answered %d", i, code)
		}
	}
	if code := start("203.0.113.1"); code != http.StatusTooManyRequests {
		t.Fatalf("one address over its share answered %d", code)
	}
	for i := 0; len(waiting(t, tokens)) < maxSignIns; i++ {
		start("198.51.100." + string(rune('a'+i)))
	}
	first := waiting(t, tokens)[0].ID
	if code := start("192.0.2.9"); code != http.StatusOK {
		t.Fatalf("a full host refused the newest: %d", code)
	}
	if got := waiting(t, tokens); len(got) != maxSignIns || got[0].ID == first {
		t.Fatal("the oldest sign-in wasn't ended to make room")
	}

	// One the phone declined no longer counts against its address.
	fresh := oauthTokens()
	client = register(t, fresh, redirect)
	tokens = fresh
	for i := 0; i < maxSignInsPerAddress; i++ {
		start("203.0.113.2")
	}
	if err := tokens.DenySignIn(waiting(t, tokens)[0].ID, "phone-1"); err != nil {
		t.Fatal(err)
	}
	if code := start("203.0.113.2"); code != http.StatusOK {
		t.Fatalf("after a decline, the address answered %d", code)
	}
}

// Two posts of the right code at once let the app in once.
func TestOAuthConfirmTwiceMakesOneToken(t *testing.T) {
	tokens := oauthTokens()
	redirect := "https://claude.ai/api/mcp/auth_callback"
	_, id := startSignIn(t, tokens, register(t, tokens, redirect), redirect)
	code, err := tokens.ApproveSignIn(id, "", everything, "phone-1")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	redirects := make([]string, 2)
	for i := range redirects {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, redirects[i] = confirm(t, tokens, id, code)
		}()
	}
	wg.Wait()
	list, _ := tokens.List()
	if len(list) != 1 || redirects[0] == "" || redirects[0] != redirects[1] {
		t.Fatalf("%d apps, redirects %q", len(list), redirects)
	}
}

// failingRefresh is a store whose refresh lookup fails, as a busy database might.
type failingRefresh struct{ *memTokens }

func (failingRefresh) MCPTokenByRefresh([]byte) (store.MCPRefresh, bool, error) {
	return store.MCPRefresh{}, false, errors.New("database is locked")
}

// A store failure isn't the token's fault: the app is told to try again,
// stays signed in, and sees no database text.
func TestOAuthRefreshStoreFailureIsServerError(t *testing.T) {
	saved := newMemTokens()
	tokens := NewTokens(TokensConfig{
		Store: failingRefresh{saved}, On: func() bool { return true }, Events: emittest.Sink{}, HostID: func() string { return testHost },
		URL: func() string { return "https://h-x.repogo.dev" + Path }, ServesPlugin: noPlugins,
	})
	if _, err := tokens.create("Claude", agent.PermissionApprovalRequired, "", everything); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refreshPrefix + "anything"}}
	rec := oauthDo(t, tokens, http.MethodPost, "/oauth/token", form.Encode(), "application/x-www-form-urlencoded")
	if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "locked") || !signedIn(tokens) {
		t.Fatalf("answered %d %s", rec.Code, rec.Body.String())
	}
}

// The right code tells the phones which sign-in finished, once; a wrong one
// tells them nothing.
func TestOAuthRightCodeSaysWhichSignInFinished(t *testing.T) {
	var sent []emit.Event
	var alerts heard
	tokens := NewTokens(TokensConfig{
		Store: newMemTokens(), On: func() bool { return true }, HostID: func() string { return testHost },
		Events:       emittest.Sink{OnAll: func(ev emit.Event) { sent = append(sent, ev) }},
		Alerts:       &alerts,
		URL:          func() string { return "https://h-" + testHost + ".repogo.dev" + Path },
		ServesPlugin: noPlugins,
	})
	redirect := "https://claude.ai/api/mcp/auth_callback"
	q := url.Values{
		"response_type": {"code"}, "client_id": {register(t, tokens, redirect)}, "redirect_uri": {redirect},
		"code_challenge": {"a-challenge"}, "code_challenge_method": {"S256"}, "resource": {tokens.URL()},
	}
	oauthDo(t, tokens, http.MethodGet, "/oauth/authorize?"+q.Encode(), "", "")
	id := waiting(t, tokens)[0].ID
	// Its start reached every client, and the phones' push asked for it.
	if len(sent) != 1 || sent[0] != (SignInStarted{ID: id}) || len(alerts.asking) != 1 || alerts.asking[0] != id {
		t.Fatalf("on start, sent %v, asked %v", sent, alerts.asking)
	}
	sent = nil
	code, err := tokens.ApproveSignIn(id, "", everything, "phone-1")
	if err != nil {
		t.Fatal(err)
	}
	// Every other device hears it was allowed, and by whom, to close its sheet.
	if len(sent) != 1 || sent[0] != (SignInAnswered{ID: id, Allowed: true, By: "phone-1"}) {
		t.Fatalf("on Allow, sent %v", sent)
	}
	sent = nil
	if status, _ := tokens.SignInStatus(id); status != "allowed" {
		t.Fatalf("before the code, status %q", status)
	}
	confirm(t, tokens, id, "000000")
	if len(sent) != 0 {
		t.Fatalf("a wrong code sent %v", sent)
	}
	confirm(t, tokens, id, code)
	confirm(t, tokens, id, code)
	if len(sent) != 1 || sent[0] != (SignInCompleted{ID: id}) {
		t.Fatalf("sent %v", sent)
	}
	// A phone that missed the event still learns it.
	if status, _ := tokens.SignInStatus(id); status != "completed" {
		t.Fatalf("after the code, status %q", status)
	}
	if status, _ := tokens.SignInStatus("nope"); status != "ended" {
		t.Fatalf("an unknown sign-in is %q", status)
	}
	// And the other phones hear which app got in, and which phone let it.
	if len(alerts.connected) != 1 || alerts.connected[0].App != "Claude" || alerts.connected[0].By != "phone-1" {
		t.Fatalf("alerted %+v", alerts.connected)
	}
}

// A sign-in that doesn't name its server is refused rather than read as
// "everything"; one past its wait makes no token when its code comes late.
func TestOAuthNeedsResourceAndTime(t *testing.T) {
	tokens := oauthTokens()
	redirect := "https://claude.ai/api/mcp/auth_callback"
	q := url.Values{
		"response_type": {"code"}, "client_id": {register(t, tokens, redirect)}, "redirect_uri": {redirect},
		"code_challenge": {"x"}, "code_challenge_method": {"S256"},
	}
	if rec := oauthDo(t, tokens, http.MethodGet, "/oauth/authorize?"+q.Encode(), "", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("no resource answered %d", rec.Code)
	}

	_, id := startSignIn(t, tokens, register(t, tokens, redirect), redirect)
	code, err := tokens.ApproveSignIn(id, "", everything, "phone-1")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Add(signInWait + time.Second)
	tokens.now = func() time.Time { return now }
	if st, _ := confirm(t, tokens, id, code); st == "approved" || signedIn(tokens) {
		t.Fatalf("a late code: %s, signed in %v", st, signedIn(tokens))
	}
}

// An Allow stands: a later decline, from any phone or sheet, leaves its code good.
func TestOAuthAllowStands(t *testing.T) {
	tokens := oauthTokens()
	redirect := "https://claude.ai/api/mcp/auth_callback"
	_, id := startSignIn(t, tokens, register(t, tokens, redirect), redirect)
	code, _ := tokens.ApproveSignIn(id, "", everything, "phone-1")
	if err := tokens.DenySignIn(id, "phone-1"); err == nil {
		t.Fatal("a decline ended an Allow")
	}
	if st, _ := confirm(t, tokens, id, code); st != "approved" {
		t.Fatalf("its code stopped working: %s", st)
	}
}

// The mode an app was allowed with changes later, and its next call reads it.
func TestSetModeChangesAnAppsMode(t *testing.T) {
	tokens := oauthTokens()
	redirect := "https://claude.ai/api/mcp/auth_callback"
	client := register(t, tokens, redirect)
	verifier, id := startSignIn(t, tokens, client, redirect)
	back, _ := url.Parse(approveWithCode(t, tokens, id, agent.PermissionFullAccess))
	form := url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "code_verifier": {verifier}, "redirect_uri": {redirect}}
	rec := oauthDo(t, tokens, http.MethodPost, "/oauth/token", form.Encode(), "application/x-www-form-urlencoded")
	var out struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	tok, _ := tokens.Check(out.AccessToken)
	if _, err := tokens.SetMode(tok.ID, "root"); err == nil {
		t.Fatal("an unknown mode was saved")
	}
	if _, err := tokens.SetMode(tok.ID, agent.PermissionApprovalRequired); err != nil {
		t.Fatal(err)
	}
	if tok, _ := tokens.Check(out.AccessToken); tok.PermissionMode != string(agent.PermissionApprovalRequired) {
		t.Fatalf("mode %s", tok.PermissionMode)
	}
}
