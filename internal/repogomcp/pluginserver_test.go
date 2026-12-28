package repogomcp

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/plugins"
	"github.com/repogoapp/host/internal/rpc"
)

// signInFor runs a whole sign-in whose app names resource, and answers the
// app's access token and the sign-in as the phone saw it.
func signInFor(t *testing.T, tokens *Tokens, resource string) (string, SignIn) {
	t.Helper()
	redirect := "https://claude.ai/api/mcp/auth_callback"
	verifier := "a-verifier-long-enough-to-count-for-pkce-0123456789"
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type": {"code"}, "client_id": {register(t, tokens, redirect)}, "redirect_uri": {redirect},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
		"resource": {resource},
	}
	if rec := oauthDo(t, tokens, http.MethodGet, "/oauth/authorize?"+q.Encode(), "", ""); rec.Code != http.StatusOK {
		t.Fatalf("authorize answered %d %s", rec.Code, rec.Body.String())
	}
	asked := waiting(t, tokens)[0]
	back, _ := url.Parse(approveWithCode(t, tokens, asked.ID, agent.PermissionApprovalRequired))
	form := url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "code_verifier": {verifier}}
	rec := oauthDo(t, tokens, http.MethodPost, "/oauth/token", form.Encode(), "application/x-www-form-urlencoded")
	var out struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return out.AccessToken, asked
}

// An app signing in to a plugin's address is let in to that plugin only, and
// the phone sees which.
func TestPluginSignInScopesTheApp(t *testing.T) {
	tokens := testTokens(true)
	access, asked := signInFor(t, tokens, tokens.PluginURL("deploys"))
	if asked.Plugin != "deploys" {
		t.Fatalf("the phone saw plugin %q", asked.Plugin)
	}
	if tok, ok := tokens.Check(access); !ok || tok.Scope != "plugin:deploys" || ScopedPlugin(tok.Scope) != "deploys" {
		t.Fatalf("token %+v %v", tok, ok)
	}
	everything, asked := signInFor(t, tokens, tokens.URL())
	if tok, _ := tokens.Check(everything); asked.Plugin != "" || tok.Scope != "" {
		t.Fatalf("RepoGo's own address gave plugin %q, scope %q", asked.Plugin, tok.Scope)
	}
}

// A sign-in naming a plugin that doesn't serve itself, or another site,
// never reaches the phone.
func TestPluginSignInRefusesAddressesNotServed(t *testing.T) {
	tokens := testTokens(true)
	redirect := "https://claude.ai/api/mcp/auth_callback"
	client := register(t, tokens, redirect)
	for _, resource := range []string{tokens.PluginURL("notes"), "https://evil.example/mcp/deploys"} {
		q := url.Values{"response_type": {"code"}, "client_id": {client}, "redirect_uri": {redirect},
			"code_challenge": {"x"}, "code_challenge_method": {"S256"}, "resource": {resource}}
		if rec := oauthDo(t, tokens, http.MethodGet, "/oauth/authorize?"+q.Encode(), "", ""); rec.Code != http.StatusBadRequest {
			t.Errorf("%s answered %d", resource, rec.Code)
		}
	}
	if len(waiting(t, tokens)) != 0 {
		t.Fatal("a sign-in for an address not served reached the phone")
	}
}

// Each server takes only the apps let in to it.
func TestPluginAndRepoGoRefuseEachOthersApps(t *testing.T) {
	tokens := testTokens(true)
	s := externalServer(t, hostRouter(t, map[string]rpc.Caller{}), tokens)
	plugin, _ := tokens.create("Claude", agent.PermissionApprovalRequired, pluginScope("deploys"), everything)
	everything, _ := tokens.create("Claude", agent.PermissionApprovalRequired, "", everything)

	if rec := postExternal(t, s, plugin.Access, "tools/list", nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("RepoGo's server took a plugin's app: %d", rec.Code)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp/deploys", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	req.Header.Set("Authorization", "Bearer "+everything.Access)
	rec := httptest.NewRecorder()
	s.ServePlugin(rec, req, "deploys")
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Header().Get("WWW-Authenticate"), "/.well-known/oauth-protected-resource/mcp/deploys") {
		t.Errorf("the plugin's server took an app let in to everything: %d %q", rec.Code, rec.Header().Get("WWW-Authenticate"))
	}
}

// A plugin's discovery document names its own address; a plugin that
// doesn't serve itself has none.
func TestPluginResourceMetadata(t *testing.T) {
	tokens := testTokens(true)
	var doc struct {
		Resource string `json:"resource"`
	}
	rec := oauthDo(t, tokens, http.MethodGet, "/.well-known/oauth-protected-resource/mcp/deploys", "", "")
	_ = json.Unmarshal(rec.Body.Bytes(), &doc)
	if rec.Code != http.StatusOK || doc.Resource != tokens.PluginURL("deploys") {
		t.Fatalf("deploys: %d %+v", rec.Code, doc)
	}
	if rec := oauthDo(t, tokens, http.MethodGet, "/.well-known/oauth-protected-resource/mcp/notes", "", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("notes answered %d", rec.Code)
	}
}

// A method becomes a tool named without its plugin, hinted by its effect;
// a tool name finds its method again, underscores and all.
func TestPluginMethodTools(t *testing.T) {
	detail := plugins.Detail{Name: "deploys", Methods: []plugins.DetailMethod{
		{Name: "deploys.status", Effect: "read", InputSchema: json.RawMessage(`{"type":"object","properties":{"service":{"type":"string"}}}`)},
		{Name: "deploys.ship_it", Effect: "write"},
		{Name: "deploys.runs.delete", Effect: "destructive"},
		{Name: "deploys.ring", Effect: "write", Approve: "Ring {{name}}?"},
	}}
	read, write, destroy := pluginMethodTool("deploys", detail.Methods[0]), pluginMethodTool("deploys", detail.Methods[1]),
		pluginMethodTool("deploys", detail.Methods[2])
	if read.Name != "status" || !read.Annotations.ReadOnlyHint || read.Annotations.DestructiveHint != nil || read.InputSchema["properties"] == nil {
		t.Errorf("read %+v", read)
	}
	if write.Name != "ship_it" || write.Annotations.ReadOnlyHint || write.Annotations.DestructiveHint == nil || *write.Annotations.DestructiveHint {
		t.Errorf("write %+v", write)
	}
	if destroy.Name != "runs_delete" || destroy.Annotations.DestructiveHint == nil || !*destroy.Annotations.DestructiveHint {
		t.Errorf("destructive %+v", destroy)
	}
	for tool, method := range map[string]string{"ship_it": "deploys.ship_it", "runs_delete": "deploys.runs.delete"} {
		if got, ok := pluginMethodNamed(detail, tool); !ok || got != method {
			t.Errorf("%s found %q %v", tool, got, ok)
		}
	}
	if ring := pluginMethodTool("deploys", detail.Methods[3]); !*ring.Annotations.DestructiveHint ||
		!strings.Contains(ring.Description, `before it runs: "Ring {{name}}?"`) {
		t.Errorf("an ask-first write %+v", ring)
	}
	if _, ok := pluginMethodNamed(detail, "nope"); ok {
		t.Error("an unknown tool found a method")
	}
}

// A plugin's sign-in is always let in at the strictest level, whatever the
// phone sends: it starts no chats, and its ask-first methods stay refused.
func TestPluginSignInIsAlwaysStrictest(t *testing.T) {
	tokens := testTokens(true)
	redirect := "https://claude.ai/api/mcp/auth_callback"
	verifier := "a-verifier-long-enough-to-count-for-pkce-0123456789"
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type": {"code"}, "client_id": {register(t, tokens, redirect)}, "redirect_uri": {redirect},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"},
		"resource": {tokens.PluginURL("deploys")},
	}
	oauthDo(t, tokens, http.MethodGet, "/oauth/authorize?"+q.Encode(), "", "")
	back, _ := url.Parse(approveWithCode(t, tokens, waiting(t, tokens)[0].ID, agent.PermissionFullAccess))
	form := url.Values{"grant_type": {"authorization_code"}, "code": {back.Query().Get("code")}, "code_verifier": {verifier}}
	rec := oauthDo(t, tokens, http.MethodPost, "/oauth/token", form.Encode(), "application/x-www-form-urlencoded")
	var out struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	if tok, ok := tokens.Check(out.AccessToken); !ok || tok.PermissionMode != string(agent.PermissionApprovalRequired) {
		t.Fatalf("a plugin's app got %+v", tok)
	}
}
