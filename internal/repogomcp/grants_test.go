package repogomcp

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/rpc"
)

// A new sign-in may call everything, and its page lists each host method,
// with hosts.list under the other environments' one switch.
func TestNewAppGetsEverything(t *testing.T) {
	tokens := testTokens(true)
	s := externalServer(t, hostRouter(t, map[string]rpc.Caller{}), tokens)
	made, err := tokens.create("Claude", agent.PermissionApprovalRequired, "", everything)
	if err != nil {
		t.Fatal(err)
	}
	all, switches, err := s.AppTools(t.Context(), made.Token.ID)
	if err != nil || !all {
		t.Fatalf("all %v err %v", all, err)
	}
	names := map[string]bool{}
	for _, sw := range switches {
		if !sw.On {
			t.Errorf("%s is off for a new app", sw.Name)
		}
		names[sw.Name] = true
	}
	if !names["chats.pin"] || !names[grantHosts] || names["hosts.list"] {
		t.Fatalf("switches %v", names)
	}
	if _, _, err := s.AppTools(t.Context(), "missing"); err == nil {
		t.Fatal("an app that isn't signed in answered")
	}
}

// What's switched off is left out of tools/list and refused when called
// anyway; a name the server doesn't offer isn't saved.
func TestSwitchedOffToolsAreHiddenAndRefused(t *testing.T) {
	calls := map[string]rpc.Caller{}
	tokens := testTokens(true)
	s := externalServer(t, hostRouter(t, calls), tokens)
	made, err := tokens.create("Claude", agent.PermissionApprovalRequired, "", everything)
	if err != nil {
		t.Fatal(err)
	}
	all, switches, err := s.SetAppTools(t.Context(), made.Token.ID, false, []string{"chats.pin", "lab.nope"})
	if err != nil || all {
		t.Fatalf("all %v err %v", all, err)
	}
	var on []string
	for _, sw := range switches {
		if sw.On {
			on = append(on, sw.Name)
		}
	}
	if !slices.Equal(on, []string{"chats.pin"}) {
		t.Fatalf("on %v", on)
	}

	listed := listedTools(t, s, made.Access)
	if !slices.Contains(listed, "chats_pin") || slices.Contains(listed, "chats_start") || slices.Contains(listed, "hosts_list") {
		t.Fatalf("listed %v", listed)
	}

	rec := postExternal(t, s, made.Access, "tools/call", map[string]any{"name": "chats_start", "arguments": map[string]any{}})
	if _, ran := calls["chats.start"]; ran || !strings.Contains(rec.Body.String(), "isn't allowed chats.start") {
		t.Fatalf("chats_start answered %s", rec.Body.String())
	}
	rec = postExternal(t, s, made.Access, "tools/call", map[string]any{
		"name": "chats_pin", "arguments": map[string]any{"chat_id": "codex:a", "pinned": true, "host": "other"},
	})
	if _, ran := calls["chats.pin"]; ran || !strings.Contains(rec.Body.String(), "isn't allowed other environments") {
		t.Fatalf("chats_pin on another environment answered %s", rec.Body.String())
	}

	if all, _, err := s.SetAppTools(t.Context(), made.Token.ID, true, nil); err != nil || !all {
		t.Fatalf("back to everything: %v %v", all, err)
	}
	if listed := listedTools(t, s, made.Access); !slices.Contains(listed, "chats_send") || slices.Contains(listed, "chats_start") {
		t.Fatalf("after all, listed %v", listed)
	}
}

// Starting a chat keeps its own switch when chats_send does it.
func TestSendingDoesntGrantStarting(t *testing.T) {
	calls := map[string]rpc.Caller{}
	tokens := testTokens(true)
	s := externalServer(t, hostRouter(t, calls), tokens)
	made, err := tokens.create("Claude", agent.PermissionApprovalRequired, "", everything)
	if err != nil {
		t.Fatal(err)
	}
	send := func(target map[string]any) (string, bool) {
		t.Helper()
		clear(calls)
		rec := postExternal(t, s, made.Access, "tools/call", map[string]any{"name": "chats_send", "arguments": map[string]any{"target": target}})
		_, ran := calls["chats.send"]
		return rec.Body.String(), ran
	}
	fresh, existing := map[string]any{"cwd": "/srv/demo"}, map[string]any{"chat_id": "codex:a"}
	for _, test := range []struct {
		on              string
		allowed, denied map[string]any
		refusal         string
	}{
		{"chats.send", existing, fresh, "isn't allowed chats.start"},
		{"chats.start", fresh, existing, "isn't allowed chats.send"},
	} {
		if _, _, err := s.SetAppTools(t.Context(), made.Token.ID, false, []string{test.on}); err != nil {
			t.Fatal(err)
		}
		if listed := listedTools(t, s, made.Access); !slices.Contains(listed, "chats_send") {
			t.Errorf("%s alone lists %v", test.on, listed)
		}
		if body, ran := send(test.denied); ran || !strings.Contains(body, test.refusal) {
			t.Errorf("%s alone answered %s", test.on, body)
		}
		if body, ran := send(test.allowed); !ran {
			t.Errorf("%s alone refused %s", test.on, body)
		}
	}
}

func TestGrants(t *testing.T) {
	g := grants{"chats.pin", "plugin:lab"}
	if !g.allows("chats.pin") || g.allows("chats.start") || g.all() {
		t.Error("a list allows only what it names")
	}
	if g.allowsMethod("hosts.list") || !(grants{grantHosts}).allowsMethod("hosts.list") {
		t.Error("hosts.list goes with the other environments")
	}
	if !g.anyPlugin() || (grants{"chats.pin"}).anyPlugin() || !(grants{grantAll}).anyPlugin() {
		t.Error("anyPlugin")
	}
	for _, c := range []struct {
		tool, args, plugin string
		named              bool
	}{
		{pluginCallTool.Name, `{"method":"lab.notes.list"}`, "lab", true},
		{pluginsTool.Name, `{"plugin":"lab"}`, "lab", true},
		{pluginsTool.Name, `{}`, "", false},
	} {
		if plugin, named := pluginNamed(c.tool, json.RawMessage(c.args)); plugin != c.plugin || named != c.named {
			t.Errorf("%s %s: %q %v", c.tool, c.args, plugin, named)
		}
	}
}

// everything is a new sign-in's tools.
var everything = []string{grantAll}

// listedTools is the names tools/list answers the app.
func listedTools(t *testing.T, s *Server, access string) []string {
	t.Helper()
	var listed struct {
		Result struct {
			Tools []tool `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal(postExternal(t, s, access, "tools/list", nil).Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	names := make([]string, 0, len(listed.Result.Tools))
	for _, tl := range listed.Result.Tools {
		names = append(names, tl.Name)
	}
	return names
}

// What's picked with Allow is what the app's token may call, less what the
// server doesn't offer; the sheet picks from everything, all off, and an
// Allow with nothing on is refused.
func TestSignInPicksTools(t *testing.T) {
	tokens := testTokens(true)
	s := externalServer(t, hostRouter(t, map[string]rpc.Caller{}), tokens)
	redirect := "https://claude.ai/api/mcp/auth_callback"
	q := url.Values{
		"response_type": {"code"}, "client_id": {register(t, tokens, redirect)}, "redirect_uri": {redirect},
		"code_challenge": {"a-challenge"}, "code_challenge_method": {"S256"}, "resource": {tokens.URL()},
	}
	oauthDo(t, tokens, http.MethodGet, "/oauth/authorize?"+q.Encode(), "", "")
	id := waiting(t, tokens)[0].ID

	offered, err := s.SignInTools(t.Context(), id)
	if err != nil || !slices.ContainsFunc(offered, func(sw ToolSwitch) bool { return sw.Name == "chats.pin" && !sw.On }) ||
		slices.ContainsFunc(offered, func(sw ToolSwitch) bool { return sw.On }) {
		t.Fatalf("offered %+v %v, want chats.pin and every switch off", offered, err)
	}
	if _, err := s.ApproveSignIn(t.Context(), id, agent.PermissionApprovalRequired, false, []string{"lab.nope"}, "phone-1"); err == nil {
		t.Fatal("an Allow with nothing on was let in")
	}
	code, err := s.ApproveSignIn(t.Context(), id, agent.PermissionApprovalRequired, false, []string{"chats.pin", "lab.nope"}, "phone-1")
	if err != nil {
		t.Fatal(err)
	}
	if st, _ := confirm(t, tokens, id, code); st != "approved" {
		t.Fatalf("confirm %s", st)
	}
	list, err := tokens.List()
	if err != nil || len(list) != 1 || !slices.Equal(list[0].Tools, []string{"chats.pin"}) {
		t.Fatalf("tokens %+v %v", list, err)
	}
	if _, err := s.SignInTools(t.Context(), id); err == nil {
		t.Fatal("an answered sign-in still offered tools")
	}
}

// With every switch off, tools/list is an empty list, not null.
func TestNothingOnListsNoTools(t *testing.T) {
	tokens := testTokens(true)
	s := externalServer(t, hostRouter(t, map[string]rpc.Caller{}), tokens)
	made, err := tokens.create("Claude", agent.PermissionApprovalRequired, "", []string{})
	if err != nil {
		t.Fatal(err)
	}
	if body := postExternal(t, s, made.Access, "tools/list", nil).Body.String(); !strings.Contains(body, `"tools":[]`) {
		t.Fatalf("tools/list answered %s", body)
	}
}

// The reads that answer about every plugin keep only the plugins switched on.
func TestPluginReadsKeepOnlyGrantedPlugins(t *testing.T) {
	out := json.RawMessage(`{"lines":[{"plugin":"lab","text":"a"},{"plugin":"x","text":"b"}]}`)
	got := string((grants{"plugin:lab"}).keepPlugins("plugins.logs", out))
	if !strings.Contains(got, `"lab"`) || strings.Contains(got, `"x"`) {
		t.Fatalf("kept %s", got)
	}
	if got := (grants{grantAll}).keepPlugins("plugins.logs", out); string(got) != string(out) {
		t.Fatalf("everything allowed changed it: %s", got)
	}
}

// The names RepoGo's own paths use are no plugin's.
func TestReservedPluginNames(t *testing.T) {
	tokens := testTokens(true)
	for _, name := range []string{"repogo", "mcp", "oauth"} {
		if url := tokens.PluginURL(name); url != "" {
			t.Errorf("%s has a plugin address %s", name, url)
		}
	}
}
