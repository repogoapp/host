package repogomcp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit/emittest"
	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/store"
)

// memTokens is mcp_tokens and mcp_retired_refresh in memory.
type memTokens struct {
	rows    map[string]store.MCPToken
	secrets map[string]store.MCPSecrets
	// retired is each app's traded refresh tokens, oldest first.
	retired map[string][]retiredRefresh
}

type retiredRefresh struct {
	hash string
	at   int64
}

func newMemTokens() *memTokens {
	return &memTokens{rows: map[string]store.MCPToken{}, secrets: map[string]store.MCPSecrets{}, retired: map[string][]retiredRefresh{}}
}

func (m *memTokens) MCPTokens() ([]store.MCPToken, error) {
	out := []store.MCPToken{}
	for _, t := range m.rows {
		out = append(out, t)
	}
	return out, nil
}

func (m *memTokens) MCPTokenByHash(hash []byte) (store.MCPToken, bool, error) {
	for id, s := range m.secrets {
		if string(s.AccessHash) == string(hash) {
			return m.rows[id], true, nil
		}
	}
	return store.MCPToken{}, false, nil
}

func (m *memTokens) MCPTokenByRefresh(hash []byte) (store.MCPRefresh, bool, error) {
	for id, s := range m.secrets {
		found := store.MCPRefresh{Token: m.rows[id], ExpiresAt: s.RefreshExpiresAt}
		if string(s.RefreshHash) == string(hash) {
			found.Current = true
			return found, true, nil
		}
		for i, r := range m.retired[id] {
			if r.hash == string(hash) {
				found.RetiredAt, found.Latest = r.at, i == len(m.retired[id])-1
				return found, true, nil
			}
		}
	}
	return store.MCPRefresh{}, false, nil
}

func (m *memTokens) AddMCPToken(t store.MCPToken, secrets store.MCPSecrets) error {
	m.rows[t.ID], m.secrets[t.ID] = t, secrets
	return nil
}

func (m *memTokens) RotateMCPToken(id string, secrets store.MCPSecrets, retired []byte, at int64) error {
	t := m.rows[id]
	t.ExpiresAt = secrets.AccessExpiresAt
	m.rows[id], m.secrets[id] = t, secrets
	m.retired[id] = append(m.retired[id], retiredRefresh{string(retired), at})
	return nil
}

func (m *memTokens) TouchMCPToken(id string, at int64) error {
	t := m.rows[id]
	t.LastUsedAt = at
	m.rows[id] = t
	return nil
}

func (m *memTokens) SetMCPTokenTools(id string, tools []string) error {
	t := m.rows[id]
	t.Tools = tools
	m.rows[id] = t
	return nil
}

func (m *memTokens) SetMCPTokenMode(id, mode string) error {
	t := m.rows[id]
	t.PermissionMode = mode
	m.rows[id] = t
	return nil
}

func (m *memTokens) DeleteMCPToken(id string) error {
	delete(m.rows, id)
	delete(m.secrets, id)
	delete(m.retired, id)
	return nil
}

func testTokens(on bool) *Tokens {
	return NewTokens(TokensConfig{
		Store: newMemTokens(), On: func() bool { return on }, Events: emittest.Sink{}, HostID: func() string { return testHost },
		URL:          func() string { return "https://h-" + testHost + ".repogo.dev" + Path },
		ServesPlugin: func(plugin string) bool { return plugin == "deploys" },
	})
}

func noPlugins(string) bool { return false }

// heard is what a test's Tokens pushed the phones.
type heard struct {
	connected               []Connected
	revoked, copied, asking []string
	revokedBy               []device.ID
}

func (h *heard) Asking(s SignIn)       { h.asking = append(h.asking, s.ID) }
func (h *heard) Connected(c Connected) { h.connected = append(h.connected, c) }
func (h *heard) Revoked(app string, by device.ID) {
	h.revoked, h.revokedBy = append(h.revoked, app), append(h.revokedBy, by)
}
func (h *heard) Copied(app string) { h.copied = append(h.copied, app) }

// alertedTokens is testTokens with what it pushes kept in h.
func alertedTokens(h *heard) *Tokens {
	tokens := testTokens(true)
	tokens.alerts = h
	return tokens
}

// bareTokens keeps its apps in s, with no address and no plugins of its own.
func bareTokens(s TokenStore, on bool) *Tokens {
	return NewTokens(TokensConfig{
		Store: s, On: func() bool { return on }, Events: emittest.Sink{}, HostID: func() string { return "" }, URL: func() string { return "" },
		ServesPlugin: noPlugins,
	})
}

// signedIn reports whether any app is signed in.
func signedIn(tokens *Tokens) bool {
	list, err := tokens.List()
	return err == nil && len(list) > 0
}

// waiting is the sign-ins waiting on the phone.
func waiting(t *testing.T, tokens *Tokens) []SignIn {
	t.Helper()
	list, err := tokens.SignIns()
	if err != nil {
		t.Fatal(err)
	}
	return list
}

func TestTokensCreateCheckRevoke(t *testing.T) {
	tokens := testTokens(true)
	if signedIn(tokens) {
		t.Fatal("Any with no tokens")
	}
	made, err := tokens.create("Cursor", agent.PermissionApprovalRequired, "", everything)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(made.Access, tokenPrefix) || made.Token.Name != "Cursor" ||
		made.Token.PermissionMode != string(agent.PermissionApprovalRequired) {
		t.Fatalf("made %+v", made)
	}
	if !signedIn(tokens) {
		t.Fatal("Any after Create")
	}
	if got, ok := tokens.Check(made.Access); !ok || got.ID != made.Token.ID || got.LastUsedAt == 0 {
		t.Fatalf("Check = %+v, %v", got, ok)
	}
	for _, wrong := range []string{"", made.Access + "x", strings.TrimPrefix(made.Access, tokenPrefix)} {
		if _, ok := tokens.Check(wrong); ok {
			t.Errorf("Check(%q) passed", wrong)
		}
	}
	if err := tokens.Revoke(made.Token.ID, ""); err != nil {
		t.Fatal(err)
	}
	if _, ok := tokens.Check(made.Access); ok || signedIn(tokens) {
		t.Fatal("a revoked token still works")
	}
}

// An app's name is anyone's to choose, so it's trimmed, cut short and never
// empty; an unknown mode is refused.
func TestClientNameAndModeRules(t *testing.T) {
	if got := clientName("   "); got != "MCP client" {
		t.Errorf("an empty name became %q", got)
	}
	long := strings.Repeat("é", maxClientName+10)
	if got := clientName(long); utf8.RuneCountInString(got) != maxClientName || !utf8.ValidString(got) {
		t.Errorf("a long name became %d characters", utf8.RuneCountInString(got))
	}
	if mode, err := permissionMode(""); err != nil || mode != agent.PermissionApprovalRequired {
		t.Errorf("an empty mode: %q %v", mode, err)
	}
	if _, err := permissionMode("root"); err == nil {
		t.Error("an unknown mode was accepted")
	}
}

// A release host makes and accepts none, even one already saved.
func TestTokensOffOnARelease(t *testing.T) {
	saved := newMemTokens()
	made, err := bareTokens(saved, true).create("Cursor", agent.PermissionApprovalRequired, "", everything)
	if err != nil {
		t.Fatal(err)
	}
	off := bareTokens(saved, false)
	if _, err := off.SignIns(); err != ErrTokensOff {
		t.Errorf("SignIns = %v", err)
	}
	if _, ok := off.Check(made.Access); ok || signedIn(off) {
		t.Error("a release accepted a token")
	}
}

func externalServer(t *testing.T, router *rpc.Router, tokens *Tokens) *Server {
	t.Helper()
	return New(Config{
		URL: func() string { return "http://127.0.0.1:1/mcp/repogo" }, On: func(string) bool { return true },
		Browser: newFakePhone(true, nil).browser, Plugins: pluginsService(t, ""), MCP: mcpServiceFunc(t),
		Router: func() *rpc.Router { return router }, Tokens: tokens, Home: t.TempDir(),
	})
}

func postExternal(t *testing.T, s *Server, secret, method string, params any) *httptest.ResponseRecorder {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req := httptest.NewRequest(http.MethodPost, "/mcp/repogo", bytes.NewReader(body))
	if secret != "" {
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	rec := httptest.NewRecorder()
	s.ServeExternal(rec, req)
	return rec
}

func TestExternalNeedsAToken(t *testing.T) {
	tokens := testTokens(true)
	s := externalServer(t, hostRouter(t, map[string]rpc.Caller{}), tokens)
	for _, secret := range []string{"", "rgm_nope"} {
		if rec := postExternal(t, s, secret, "tools/list", nil); rec.Code != http.StatusUnauthorized {
			t.Errorf("secret %q answered %d", secret, rec.Code)
		}
	}
	// An agent's own session bearer is no token.
	sessionBearer := attachIn(t, s, t.TempDir())
	if rec := postExternal(t, s, sessionBearer, "tools/list", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("a session bearer answered %d", rec.Code)
	}
}

// An outside app gets the host's tools but not the browser, and calls them
// as the token: no device, its mode the most a chat it starts gets.
func TestExternalCallsAsTheToken(t *testing.T) {
	calls := map[string]rpc.Caller{}
	tokens := testTokens(true)
	s := externalServer(t, hostRouter(t, calls), tokens)
	made, err := tokens.create("Cursor", agent.PermissionAutoAcceptEdits, "", everything)
	if err != nil {
		t.Fatal(err)
	}

	rec := postExternal(t, s, made.Access, "tools/list", nil)
	var listed struct {
		Result struct {
			Tools []tool `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range listed.Result.Tools {
		names = append(names, tl.Name)
	}
	joined := "," + strings.Join(names, ",") + ","
	if !strings.Contains(joined, ",chats_pin,") || strings.Contains(joined, ",browser,") || strings.Contains(joined, ",mcp_tools,") {
		t.Fatalf("tools %s", joined)
	}

	rec = postExternal(t, s, made.Access, "tools/call", map[string]any{
		"name": "chats_pin", "arguments": map[string]any{"chat_id": "codex:a", "pinned": true},
	})
	if !strings.Contains(rec.Body.String(), `\"pinned\": true`) {
		t.Fatalf("call answered %s", rec.Body.String())
	}
	c := calls["chats.pin"]
	if c.Scope != rpc.ScopeToken || c.Device != "" || c.Agent == nil ||
		c.Agent.PermissionMode != string(agent.PermissionAutoAcceptEdits) || c.Agent.ChatID != "" || c.Agent.Child {
		t.Fatalf("caller %+v agent %+v", c, c.Agent)
	}

	// A method that isn't an agent's tool is refused, even named directly.
	rec = postExternal(t, s, made.Access, "tools/call", map[string]any{"name": "fs_delete"})
	if _, ran := calls["fs.delete"]; ran || !strings.Contains(rec.Body.String(), "unknown tool") {
		t.Fatalf("fs_delete answered %s", rec.Body.String())
	}
}

// Writing a plugin runs any code, so it's only for a token allowed full access.
func TestExternalPluginsCreateNeedsFullAccess(t *testing.T) {
	limited := store.MCPToken{PermissionMode: string(agent.PermissionAutoAcceptEdits)}
	full := store.MCPToken{PermissionMode: string(agent.PermissionFullAccess)}
	if externalOffers(limited, "plugins_create") || !externalOffers(full, "plugins_create") || !externalOffers(limited, "chats_start") {
		t.Fatal("externalOffers")
	}
}

// An outside app never reaches another environment's chats, whose host can't
// tell the app's chats from the user's; the call is refused, not run here.
func TestExternalNeverReachesOtherEnvironmentsChats(t *testing.T) {
	calls := map[string]rpc.Caller{}
	tokens := testTokens(true)
	s := externalServer(t, hostRouter(t, calls), tokens)
	made, err := tokens.create("Claude", agent.PermissionApprovalRequired, "", everything)
	if err != nil {
		t.Fatal(err)
	}
	rec := postExternal(t, s, made.Access, "tools/call", map[string]any{
		"name": "chats_pin", "arguments": map[string]any{"chat_id": "codex:a", "pinned": true, "host": "other"},
	})
	if _, ran := calls["chats.pin"]; ran || !strings.Contains(rec.Body.String(), "reaches chats only on the environment it connected to") {
		t.Fatalf("answered %s", rec.Body.String())
	}
}

// An access token works for its hour, then the app trades its refresh token
// for the next pair; the old access token and the traded refresh token stop.
func TestTokensExpireAndRefresh(t *testing.T) {
	tokens := testTokens(true)
	now := time.Now()
	tokens.now = func() time.Time { return now }
	made, err := tokens.create("Claude", agent.PermissionApprovalRequired, "", everything)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(made.Refresh, refreshPrefix) || made.Token.ExpiresAt != now.Add(accessLifetime).UnixMilli() {
		t.Fatalf("made %+v", made)
	}
	now = now.Add(accessLifetime)
	if _, ok := tokens.Check(made.Access); ok {
		t.Fatal("an expired access token worked")
	}
	next, err := tokens.Refresh(made.Refresh)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := tokens.Check(next.Access); !ok {
		t.Fatal("the new access token didn't work")
	}
	// Straight after, the traded one is refused but the app stays signed in.
	if _, err := tokens.Refresh(made.Refresh); err == nil || !signedIn(tokens) {
		t.Fatalf("a retry: %v, signed in %v", err, signedIn(tokens))
	}
	if _, err := tokens.Refresh("rgr_unknown"); err == nil {
		t.Fatal("an unknown refresh token worked")
	}
}

// The traded refresh token used again later is a copy: the app is signed out.
func TestRefreshReuseSignsOut(t *testing.T) {
	var alerts heard
	tokens := alertedTokens(&alerts)
	now := time.Now()
	tokens.now = func() time.Time { return now }
	made, err := tokens.create("Claude", agent.PermissionApprovalRequired, "", everything)
	if err != nil {
		t.Fatal(err)
	}
	next, err := tokens.Refresh(made.Refresh)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(refreshRetry + time.Second)
	if _, err := tokens.Refresh(made.Refresh); err == nil {
		t.Fatal("a copied refresh token worked")
	}
	if _, ok := tokens.Check(next.Access); ok || signedIn(tokens) {
		t.Fatal("the app wasn't signed out after a copy was used")
	}
	if len(alerts.copied) != 1 || alerts.copied[0] != "Claude" {
		t.Fatalf("the phones heard %+v", alerts)
	}
}

// A refresh token unused past refreshIdle signs the app out.
// A thief who trades a stolen refresh token twice can't bury it: the real
// app's copy, two trades old, still signs everyone out.
func TestRefreshReuseCaughtManyTradesLater(t *testing.T) {
	var alerts heard
	tokens := alertedTokens(&alerts)
	now := time.Now()
	tokens.now = func() time.Time { return now }
	made, err := tokens.create("Claude", agent.PermissionApprovalRequired, "", everything)
	if err != nil {
		t.Fatal(err)
	}
	first, err := tokens.Refresh(made.Refresh)
	if err != nil {
		t.Fatal(err)
	}
	// Within the window, but not the latest one retired: still a copy.
	if _, err := tokens.Refresh(first.Refresh); err != nil {
		t.Fatal(err)
	}
	if _, err := tokens.Refresh(made.Refresh); err == nil || signedIn(tokens) {
		t.Fatalf("the oldest refresh token: %v, signed in %v", err, signedIn(tokens))
	}
	if len(alerts.copied) != 1 {
		t.Fatalf("the phones heard %+v", alerts)
	}
}

func TestRefreshIdleExpires(t *testing.T) {
	var alerts heard
	tokens := alertedTokens(&alerts)
	now := time.Now()
	tokens.now = func() time.Time { return now }
	made, err := tokens.create("Claude", agent.PermissionApprovalRequired, "", everything)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(refreshIdle)
	if _, err := tokens.Refresh(made.Refresh); err == nil || signedIn(tokens) {
		t.Fatalf("an idle refresh token: %v, signed in %v", err, signedIn(tokens))
	}
	// Expiry is nothing to warn about.
	if len(alerts.copied) != 0 {
		t.Fatalf("an idle token pushed %v", alerts.copied)
	}
}

// A phone's revoke tells the others which app went, and which phone did it.
func TestRevokeSaysWhoDidIt(t *testing.T) {
	var alerts heard
	tokens := alertedTokens(&alerts)
	made, err := tokens.create("Cursor", agent.PermissionApprovalRequired, "", everything)
	if err != nil {
		t.Fatal(err)
	}
	if err := tokens.Revoke(made.Token.ID, "phone-1"); err != nil {
		t.Fatal(err)
	}
	if len(alerts.revoked) != 1 || alerts.revoked[0] != "Cursor" || alerts.revokedBy[0] != "phone-1" {
		t.Fatalf("the phones heard %+v", alerts)
	}
}
