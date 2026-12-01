package tunnelwire

import "testing"

func TestOAuthPathsAreExact(t *testing.T) {
	for _, p := range []string{"/.well-known/oauth-authorization-server", "/oauth/token", "/.well-known/oauth-protected-resource/mcp/repogo",
		"/.well-known/oauth-protected-resource/mcp/deploys"} {
		if !IsOAuthPath(p) {
			t.Errorf("%s refused", p)
		}
	}
	for _, p := range []string{"/oauth", "/oauth/token/x", "/.well-known/other", "/oauth/../shop/buy",
		"/.well-known/oauth-protected-resource/mcp/Bad_Name", "/.well-known/oauth-protected-resource/mcp/a/b"} {
		if IsOAuthPath(p) {
			t.Errorf("%s passed", p)
		}
	}
}

func TestMCPPluginOf(t *testing.T) {
	if p, ok := MCPPluginOf("/mcp/deploys"); !ok || p != "deploys" {
		t.Errorf("deploys: %q %v", p, ok)
	}
	for _, path := range []string{MCPPath, "/mcp/", "/mcp/a/b", "/mcp/Bad", "/other/deploys"} {
		if _, ok := MCPPluginOf(path); ok {
			t.Errorf("%s named a plugin", path)
		}
	}
}
