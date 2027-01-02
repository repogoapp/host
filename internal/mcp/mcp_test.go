package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/emit/emittest"
)

func open(t *testing.T) *Service {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "mcp.json"), emittest.Sink{})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// openServer answers initialize like an MCP server that needs no sign-in.
func openServer(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// openKeyServer is an MCP server that takes an API key: one where each
// account is its own credential, so there can be several.
func openKeyServer(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestNoAuthServerConnectsAndIsOnWhereItWasAdded(t *testing.T) {
	s := open(t)
	var pushed []Changed
	s.events = emittest.Sink{OnAll: func(ev emit.Event) { pushed = append(pushed, ev.(Changed)) }}
	up := openServer(t)
	project := t.TempDir()

	p, err := s.Probe(context.Background(), up.URL+"/mcp", "Docs", project)
	if err != nil {
		t.Fatal(err)
	}
	if p.Auth != AuthNone {
		t.Fatalf("auth = %s, want none", p.Auth)
	}
	srv, err := s.Connect(p.ProbeID, "")
	if err != nil {
		t.Fatal(err)
	}
	if srv.Label != "Docs" || len(srv.Projects) != 1 || srv.Projects[0] != project {
		t.Fatalf("server = %+v", srv)
	}
	if len(pushed) != 1 || len(pushed[0].Servers) != 1 {
		t.Fatalf("pushed %+v, want the one-server list", pushed)
	}
	if _, err := s.Connect(p.ProbeID, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a probe handle must be single use, got %v", err)
	}

	got := s.ForTurn(context.Background(), filepath.Join(project, "sub"))
	if len(got) != 1 || got[0].Name != "docs" || got[0].URL != up.URL+"/mcp" || len(got[0].Headers) != 0 {
		t.Fatalf("ForTurn = %+v", got)
	}
	if other := s.ForTurn(context.Background(), t.TempDir()); len(other) != 0 {
		t.Fatalf("a project it was not switched on for got %+v", other)
	}
}

func TestAPIKeyServerSendsItsKeyAndNeverShowsIt(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized) // no resource metadata anywhere
	}))
	defer up.Close()
	s := open(t)
	project := t.TempDir()

	p, err := s.Probe(context.Background(), up.URL, "", project)
	if err != nil || p.Auth != AuthAPIKey {
		t.Fatalf("probe = %+v, %v; want api_key", p, err)
	}
	if _, err := s.Connect(p.ProbeID, " "); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an empty key must be refused, got %v", err)
	}
	p, _ = s.Probe(context.Background(), up.URL, "", project)
	if _, err := s.Connect(p.ProbeID, "sk-secret"); err != nil {
		t.Fatal(err)
	}

	got := s.ForTurn(context.Background(), project)
	if len(got) != 1 || got[0].Headers[0].Name != "Authorization" || got[0].Headers[0].Value != "Bearer sk-secret" {
		t.Fatalf("ForTurn = %+v", got)
	}
	list, _ := json.Marshal(Changed{Servers: servers(s)})
	if strings.Contains(string(list), "sk-secret") {
		t.Fatalf("the public list carries the key: %s", list)
	}
	info, err := os.Stat(s.path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("store mode = %v, %v; want 0600", info.Mode().Perm(), err)
	}
	reopened, err := Open(s.path, emittest.Sink{})
	if err != nil || len(reopened.ForTurn(context.Background(), project)) != 1 {
		t.Fatalf("reopen lost the server: %v", err)
	}
}

// fakeAuth is an MCP server behind OAuth: RFC 9728 metadata, RFC 8414
// endpoints, open registration, and a PKCE-checking token endpoint.
type fakeAuth struct {
	*httptest.Server
	challenge string
	issued    atomic.Int32
	refreshed atomic.Int32
	expiresIn int
	// authorize and tokenURL override the endpoints the server names.
	authorize, tokenURL string
}

func newFakeAuth(t *testing.T) *fakeAuth {
	f := &fakeAuth{expiresIn: 3600}
	mux := http.NewServeMux()
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	mux.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+f.URL+`/.well-known/oauth-protected-resource"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	mux.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"resource": f.URL + "/mcp", "authorization_servers": []string{f.URL}, "scopes_supported": []string{"read"}})
	})
	mux.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
		authorize := f.authorize
		if authorize == "" {
			authorize = f.URL + "/authorize"
		}
		tokenURL := f.tokenURL
		if tokenURL == "" {
			tokenURL = f.URL + "/token"
		}
		json.NewEncoder(w).Encode(map[string]any{
			"authorization_endpoint": authorize, "token_endpoint": tokenURL,
			"registration_endpoint": f.URL + "/register", "scopes_supported": []string{"read", "offline_access"},
		})
	})
	mux.HandleFunc("/register", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			RedirectURIs []string `json:"redirect_uris"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(map[string]any{"client_id": "client-" + body.RedirectURIs[0], "redirect_uris": body.RedirectURIs})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if r.Form.Get("code") != "the-code" || base64.RawURLEncoding.EncodeToString(sum[:]) != f.challenge ||
				r.Form.Get("resource") != f.URL+"/mcp" {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"error":"invalid_grant","error_description":"bad code or verifier"}`)
				return
			}
			f.issued.Add(1)
			fmt.Fprintf(w, `{"access_token":"access-1","refresh_token":"refresh-1","expires_in":%d}`, f.expiresIn)
		case "refresh_token":
			f.refreshed.Add(1)
			fmt.Fprint(w, `{"access_token":"access-2","refresh_token":"refresh-2","expires_in":3600}`)
		}
	})
	return f
}

// The phone opens the authorization endpoint, so a server can't name another
// app's scheme, a plain http page elsewhere, or one with credentials in it.
func TestOAuthEndpointsMustBeWebPages(t *testing.T) {
	for _, endpoint := range []string{
		"javascript:alert(1)", "shortcuts://run-shortcut?name=x", "file:///etc/passwd",
		"http://example.com/authorize", "https://user:pass@example.com/authorize", "https:///authorize", "https://:443/authorize",
	} {
		for _, field := range []string{"authorization", "token"} {
			up := newFakeAuth(t)
			if field == "token" {
				up.tokenURL = endpoint
			} else {
				up.authorize = endpoint
			}
			if _, err := open(t).Probe(context.Background(), up.URL+"/mcp", "Linear", t.TempDir()); !errors.Is(err, ErrInvalid) {
				t.Errorf("probe with %s endpoint %q = %v, want ErrInvalid", field, endpoint, err)
			}
		}
	}
	up := newFakeAuth(t)
	up.authorize = "https://auth.example.com/authorize"
	if p, err := open(t).Probe(context.Background(), up.URL+"/mcp", "Linear", t.TempDir()); err != nil || p.Auth != AuthOAuth {
		t.Fatalf("an https authorization endpoint: %+v, %v", p, err)
	}
}

func TestOAuthServerSignsInWithPKCEAndRefreshes(t *testing.T) {
	up := newFakeAuth(t)
	up.expiresIn = 60 // inside the refresh window
	s := open(t)
	project := t.TempDir()

	p, err := s.Probe(context.Background(), up.URL+"/mcp", "Linear", project)
	if err != nil || p.Auth != AuthOAuth || p.NeedsManualClient {
		t.Fatalf("probe = %+v, %v", p, err)
	}
	if _, err := s.Connect(p.ProbeID, ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("an OAuth probe must not connect without sign-in, got %v", err)
	}
	p, _ = s.Probe(context.Background(), up.URL+"/mcp", "Linear", project)
	authorize, state, err := s.OAuthStart(context.Background(), p.ProbeID, "", false)
	if err != nil {
		t.Fatal(err)
	}
	q := mustQuery(t, authorize)
	up.challenge = q.Get("code_challenge")
	if q.Get("client_id") != "client-"+NativeRedirect || q.Get("redirect_uri") != NativeRedirect ||
		q.Get("state") != state || q.Get("scope") != "read offline_access" || q.Get("resource") != up.URL+"/mcp" {
		t.Fatalf("authorize query = %v", q)
	}
	if len(servers(s)) != 0 {
		t.Fatal("nothing may exist before the exchange succeeds")
	}
	if _, err := s.OAuthFinish(context.Background(), p.ProbeID, "the-code", "forged"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a mismatched state must be refused, got %v", err)
	}
	srv, err := s.OAuthFinish(context.Background(), p.ProbeID, "the-code", state)
	if err != nil {
		t.Fatal(err)
	}
	if s.servers[0].ID != srv.ID || s.servers[0].Auth != AuthOAuth || up.issued.Load() != 1 {
		t.Fatalf("stored = %+v issued=%d", s.servers, up.issued.Load())
	}

	got := s.ForTurn(context.Background(), project)
	if len(got) != 1 || got[0].Headers[0].Value != "Bearer access-2" || up.refreshed.Load() != 1 {
		t.Fatalf("ForTurn = %+v refreshed=%d; want the refreshed token", got, up.refreshed.Load())
	}
	// Stored with the rotated refresh token and a fresh expiry: no second refresh.
	s.ForTurn(context.Background(), project)
	if up.refreshed.Load() != 1 {
		t.Fatalf("refreshed %d times, want once", up.refreshed.Load())
	}
}

func TestLoopbackSignInRegistersItsOwnRedirect(t *testing.T) {
	up := newFakeAuth(t)
	s := open(t)
	p, err := s.Probe(context.Background(), up.URL+"/mcp", "", "")
	if err != nil {
		t.Fatal(err)
	}
	authorize, _, err := s.OAuthStart(context.Background(), p.ProbeID, "", true)
	if err != nil {
		t.Fatal(err)
	}
	q := mustQuery(t, authorize)
	if q.Get("redirect_uri") != LoopbackRedirect || q.Get("client_id") != "client-"+LoopbackRedirect {
		t.Fatalf("authorize query = %v", q)
	}
}

func TestAWebPageIsNotAnMCPServer(t *testing.T) {
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html>hello</html>")
	}))
	defer page.Close()
	if _, err := open(t).Probe(context.Background(), page.URL, "", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want invalid", err)
	}
	if _, err := open(t).Probe(context.Background(), "ftp://example.com", "", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want invalid", err)
	}
}

func TestSwitchesRenameAndRemove(t *testing.T) {
	s := open(t)
	up := openServer(t)
	p, _ := s.Probe(context.Background(), up.URL, "", "")
	srv, err := s.Connect(p.ProbeID, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(srv.Projects) != 0 {
		t.Fatalf("connected from nowhere, yet on in %v", srv.Projects)
	}
	project := t.TempDir()
	if err := s.SetEnabled(srv.ID, project, true); err != nil {
		t.Fatal(err)
	}
	if err := s.SetEnabled(srv.ID, project, true); err != nil || len(servers(s)[0].Projects) != 1 {
		t.Fatalf("switching on twice must not duplicate: %v %v", servers(s)[0].Projects, err)
	}
	if err := s.Rename(srv.ID, "  Mine "); err != nil || servers(s)[0].Label != "Mine" {
		t.Fatalf("rename: %v %+v", err, servers(s))
	}
	if err := s.SetEnabled(srv.ID, project, false); err != nil || len(s.ForTurn(context.Background(), project)) != 0 {
		t.Fatalf("switched off, still applied: %v", err)
	}
	if err := s.Remove(srv.ID); err != nil || len(servers(s)) != 0 {
		t.Fatalf("remove: %v", err)
	}
	if err := s.Remove(srv.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want not found", err)
	}
}

// A change the file did not take must not stay in memory, where turns would
// use it until a restart silently undid it.
func TestFailedSaveRollsBack(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "mcp.json"), emittest.Sink{})
	if err != nil {
		t.Fatal(err)
	}
	p, err := s.Probe(context.Background(), openServer(t).URL, "Docs", "")
	if err != nil {
		t.Fatal(err)
	}
	srv, err := s.Connect(p.ProbeID, "")
	if err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	if err := s.SetEnabled(srv.ID, project, true); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })

	if err := s.SetEnabled(srv.ID, project, false); err == nil {
		t.Fatal("switched off without saving")
	}
	if err := s.Rename(srv.ID, "Other"); err == nil {
		t.Fatal("renamed without saving")
	}
	if err := s.Remove(srv.ID); err == nil {
		t.Fatal("removed without saving")
	}
	list := servers(s)
	if len(list) != 1 || list[0].Label != "Docs" || len(list[0].Projects) != 1 {
		t.Fatalf("unsaved changes stuck: %+v", list)
	}
}

func TestRootIsTheMainCheckoutOfAWorktree(t *testing.T) {
	main := t.TempDir()
	meta := filepath.Join(main, ".git", "worktrees", "feat")
	if err := os.MkdirAll(meta, 0o755); err != nil {
		t.Fatal(err)
	}
	wt := t.TempDir()
	os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: "+meta+"\n"), 0o644)
	os.WriteFile(filepath.Join(meta, "commondir"), []byte("../..\n"), 0o644)
	os.MkdirAll(filepath.Join(main, "pkg"), 0o755)

	for dir, want := range map[string]string{main: main, filepath.Join(main, "pkg"): main, wt: main} {
		if got := Root(dir); got != want {
			t.Errorf("Root(%s) = %s, want %s", dir, got, want)
		}
	}
}

func TestSlugsAreUniqueToolNamespaces(t *testing.T) {
	taken := map[string]bool{}
	for _, tc := range []struct{ label, want string }{
		{"Cloudflare Docs", "cloudflare_docs"}, {"mcp.stripe.com", "mcp_stripe_com"},
		{"Cloudflare  Docs!", "cloudflare_docs_2"}, {"!!!", "server"},
	} {
		got := slug(tc.label, taken)
		taken[got] = true
		if got != tc.want {
			t.Errorf("slug(%q) = %q, want %q", tc.label, got, tc.want)
		}
	}
}

func mustQuery(t *testing.T, raw string) url.Values {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query()
}

func servers(s *Service) []Server {
	return s.List("").Servers
}

// RepoGo's own server is on by default, switched for the whole environment
// (not per project), kept across a restart, and never renamed or removed.
func TestBuiltinIsOnUntilSwitchedOffForTheEnvironment(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mcp.json")
	var told []Changed
	s, err := Open(path, emittest.Sink{OnAll: func(ev emit.Event) { told = append(told, ev.(Changed)) }})
	if err != nil {
		t.Fatal(err)
	}
	project := t.TempDir()
	if got := s.List(project).Builtins; len(got) != 1 || got[0].ID != BuiltinID || !got[0].On {
		t.Fatalf("builtins %+v", got)
	}
	if !s.BuiltinOn(BuiltinID) {
		t.Fatal("off before anyone switched it")
	}
	// The project is ignored: a built-in's switch is the environment's.
	if err := s.SetEnabled(BuiltinID, "", false); err != nil {
		t.Fatal(err)
	}
	if s.BuiltinOn(BuiltinID) {
		t.Fatal("still on after switching it off")
	}
	if len(told) != 1 || len(told[0].Builtins) != 1 || told[0].Builtins[0].On {
		t.Fatalf("mcp.changed %+v", told)
	}
	if err := s.Rename(BuiltinID, "Mine"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("rename: %v", err)
	}
	if err := s.Remove(BuiltinID); !errors.Is(err, ErrInvalid) {
		t.Fatalf("remove: %v", err)
	}

	reopened, err := Open(path, emittest.Sink{})
	if err != nil {
		t.Fatal(err)
	}
	if reopened.BuiltinOn(BuiltinID) {
		t.Fatal("the switch did not survive a restart")
	}
	if err := reopened.SetEnabled(BuiltinID, project, true); err != nil || !reopened.BuiltinOn(BuiltinID) {
		t.Fatalf("switch on: %v", err)
	}
}

// A new account never takes a name another already has: it gets the next
// free number, whatever number the phone asked for.
func TestANewAccountTakesTheNextFreeName(t *testing.T) {
	s := open(t)
	url := openKeyServer(t)
	var labels []string
	for _, label := range []string{"Stripe", "Stripe", "Stripe (2)", "stripe (2)", "Other"} {
		p, err := s.ProbeAnother(context.Background(), url, label, t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		srv, err := s.Connect(p.ProbeID, "sk-"+label)
		if err != nil {
			t.Fatal(err)
		}
		labels = append(labels, srv.Label)
	}
	if want := []string{"Stripe", "Stripe (2)", "Stripe (3)", "stripe (4)", "Other"}; !slices.Equal(labels, want) {
		t.Fatalf("labels = %v, want %v", labels, want)
	}
}

// A server with no sign-in has one account: adding another switches the one
// there on for the project instead, and the list says it signs in with none.
func TestANoAuthServerKeepsOneAccount(t *testing.T) {
	s := open(t)
	up := openServer(t)
	first, second := t.TempDir(), t.TempDir()
	p, _ := s.Probe(context.Background(), up.URL+"/mcp", "Context7", first)
	made, err := s.Connect(p.ProbeID, "")
	if err != nil {
		t.Fatal(err)
	}
	p, _ = s.ProbeAnother(context.Background(), up.URL+"/mcp", "Context7", second)
	again, err := s.Connect(p.ProbeID, "")
	if err != nil {
		t.Fatal(err)
	}
	got := s.List("").Servers
	if len(got) != 1 || again.ID != made.ID || got[0].Auth != AuthNone ||
		!slices.Equal(got[0].Projects, []string{Root(first), Root(second)}) {
		t.Fatalf("servers = %+v, again = %+v", got, again)
	}
}

// A connected server labelled RepoGo cannot take the built-in's name in a turn.
func TestAConnectedServerDoesNotTakeTheBuiltinsName(t *testing.T) {
	s := open(t)
	project := t.TempDir()
	s.servers = []record{{Server: Server{ID: "x", Label: "RepoGo", URL: "https://example.com/mcp", Projects: []string{Root(project)}, Auth: AuthNone}}}
	got := s.ForTurn(context.Background(), project)
	if len(got) != 1 || got[0].Name == BuiltinID {
		t.Fatalf("servers %+v", got)
	}
}

func TestEmptyListingUsesArrays(t *testing.T) {
	list := open(t).List("")
	if list.Servers == nil || list.Builtins == nil {
		t.Fatalf("required collections must be arrays: %+v", list)
	}
}

// Reconnecting a URL keeps its connection; another account sits beside it,
// with an id and a key of its own.
func TestAnotherAccountIsItsOwnConnection(t *testing.T) {
	s := open(t)
	url := openKeyServer(t)
	ctx := context.Background()
	connect := func(probe func(context.Context, string, string, string) (Probe, error), label string) Server {
		t.Helper()
		p, err := probe(ctx, url, label, "")
		if err != nil {
			t.Fatal(err)
		}
		srv, err := s.Connect(p.ProbeID, "sk")
		if err != nil {
			t.Fatal(err)
		}
		return srv
	}
	first := connect(s.Probe, "Docs")
	again := connect(s.Probe, "Docs")
	if again.ID != first.ID || len(s.List("").Servers) != 1 {
		t.Fatalf("a reconnect made another connection: %s, %s", first.ID, again.ID)
	}
	second := connect(s.ProbeAnother, "Docs (work)")
	if second.ID == first.ID || len(s.List("").Servers) != 2 {
		t.Fatalf("another account replaced the first: %s, %s", first.ID, second.ID)
	}
	keys := map[string]bool{}
	for _, n := range keyed(s.servers) {
		keys[n.key] = true
	}
	if len(keys) != 2 {
		t.Fatalf("keys = %v", keys)
	}
}

// Signing one account in again keeps its name and its projects, and leaves
// the other account alone.
func TestSigningInAgainKeepsTheConnection(t *testing.T) {
	s := open(t)
	url := openKeyServer(t)
	ctx := context.Background()
	p, _ := s.Probe(ctx, url, "Docs", "")
	first, _ := s.Connect(p.ProbeID, "sk")
	p, _ = s.ProbeAnother(ctx, url, "Docs (2)", "")
	second, _ := s.Connect(p.ProbeID, "sk")
	a, b := t.TempDir(), t.TempDir()
	for _, project := range []string{a, b} {
		if err := s.SetEnabled(second.ID, project, true); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Rename(second.ID, "Docs (work)"); err != nil {
		t.Fatal(err)
	}

	p, err := s.ProbeAgain(ctx, second.ID, a)
	if err != nil {
		t.Fatal(err)
	}
	again, err := s.Connect(p.ProbeID, "sk")
	if err != nil {
		t.Fatal(err)
	}
	if again.ID != second.ID || again.Label != "Docs (work)" || len(again.Projects) != 2 {
		t.Fatalf("again = %+v", again)
	}
	if got := s.List("").Servers; len(got) != 2 || got[0].ID != first.ID {
		t.Fatalf("servers = %+v", got)
	}
	if _, err := s.ProbeAgain(ctx, "missing", a); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing = %v", err)
	}
}

// Which account a probe signs in is decided when it starts: a URL with two
// is refused, and a reconnect whose account was removed meanwhile fails.
func TestAProbeNamesItsAccountAtTheStart(t *testing.T) {
	s := open(t)
	url := openKeyServer(t)
	ctx := context.Background()
	p, _ := s.Probe(ctx, url, "Docs", "")
	first, _ := s.Connect(p.ProbeID, "sk")
	p, _ = s.ProbeAnother(ctx, url, "Docs (2)", "")
	if _, err := s.Connect(p.ProbeID, "sk"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Probe(ctx, url, "Docs", ""); !errors.Is(err, ErrInvalid) {
		t.Fatalf("a probe of a URL with two accounts: %v", err)
	}

	p, err := s.ProbeAgain(ctx, first.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Remove(first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Connect(p.ProbeID, "sk"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a removed account came back: %v", err)
	}
	if len(s.List("").Servers) != 1 {
		t.Fatalf("servers = %+v", s.List("").Servers)
	}
}

type recordTrip struct{ sent atomic.Int32 }

func (r *recordTrip) RoundTrip(*http.Request) (*http.Response, error) {
	r.sent.Add(1)
	return nil, errors.New("recordTrip sends nothing")
}

// A server saved before discovery checked its token address still can't
// draw a refresh token to a plain http one elsewhere.
func TestATokenGoesOnlyToAWebAddress(t *testing.T) {
	s := open(t)
	trip := &recordTrip{}
	s.http = &http.Client{Transport: trip}
	for _, endpoint := range []string{"http://example.com/token", "shortcuts://x", "https://user:pw@example.com/token"} {
		_, err := s.tokenCall(context.Background(), &oauthClient{TokenEndpoint: endpoint}, url.Values{"grant_type": {"refresh_token"}})
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", endpoint, err)
		}
	}
	if n := trip.sent.Load(); n != 0 {
		t.Fatalf("%d token requests went out", n)
	}
}
