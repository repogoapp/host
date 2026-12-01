package tunnelwire

import (
	"regexp"
	"strings"
)

// EnvPrefix starts an environment's own name, h-<host id>. Tunnel slugs
// never hold a hyphen, so the two kinds of name can't meet.
const EnvPrefix = "h-"

// hostID is a host's id as the gateway derives it from its key: 32 hex digits.
var hostID = regexp.MustCompile(`^[0-9a-f]{32}$`)

var (
	pluginName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	methodName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
)

// slug is a tunnel's name, as repogo.app makes them: random base36.
var slug = regexp.MustCompile(`^[0-9a-z]{10,32}$`)

// IsSlug is whether name could be a tunnel's, so the gateway looks up no other.
func IsSlug(name string) bool { return slug.MatchString(name) }

// EnvLabel is the DNS label of the host's environment address.
func EnvLabel(id string) string { return EnvPrefix + id }

// EnvHostID is the host id in an environment label, if label is one.
func EnvHostID(label string) (string, bool) {
	id, ok := strings.CutPrefix(label, EnvPrefix)
	return id, ok && hostID.MatchString(id)
}

// PluginRoute is what a PluginRequest's path names: /<plugin>/<method>, then
// Rest, the rest of the path, for the method to read.
type PluginRoute struct {
	Plugin string
	Method string
	Rest   string
}

// ParsePluginPath reads a request path, without its query. The gateway and
// the host both check it, so a path either refuses never reaches a plugin.
func ParsePluginPath(path string) (PluginRoute, bool) {
	parts := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 3)
	if !strings.HasPrefix(path, "/") || len(parts) < 2 || !pluginName.MatchString(parts[0]) || !methodName.MatchString(parts[1]) {
		return PluginRoute{}, false
	}
	route := PluginRoute{Plugin: parts[0], Method: parts[1]}
	if len(parts) == 3 {
		route.Rest = parts[2]
	}
	return route, true
}

// MCPPath is where RepoGo's MCP server answers on the environment's address;
// a plugin that serves itself answers at MCPPluginPath.
const MCPPath = "/mcp/repogo"

// MCPPluginPath is where plugin's own MCP server answers.
func MCPPluginPath(plugin string) string { return "/mcp/" + plugin }

// MCPPluginOf is the plugin a path names as its MCP server; false for any
// other path, RepoGo's own included.
func MCPPluginOf(path string) (string, bool) {
	plugin, ok := strings.CutPrefix(path, "/mcp/")
	return plugin, ok && pluginName.MatchString(plugin) && !ReservedPluginName(plugin)
}

// ReservedPluginName reports a name no plugin may take: "repogo" is RepoGo's
// own MCP server (MCPPath), and "mcp" and "oauth" begin the paths the host
// answers before any plugin's.
func ReservedPluginName(name string) bool {
	return name == "repogo" || name == "mcp" || name == "oauth"
}

// The sign-in an MCP client such as Claude runs before it calls MCPPath:
// OAuth's two discovery documents and its steps. They pass the gateway and
// reach the host as plugin routes do; the host serves each one.
const (
	ResourceMetadataPath    = "/.well-known/oauth-protected-resource"
	MCPResourceMetadataPath = ResourceMetadataPath + MCPPath
	AuthServerMetadataPath  = "/.well-known/oauth-authorization-server"
	OAuthRegisterPath       = "/oauth/register"
	OAuthAuthorizePath      = "/oauth/authorize"
	OAuthStatusPath         = "/oauth/status"
	OAuthTokenPath          = "/oauth/token"
)

var oauthPaths = map[string]bool{
	ResourceMetadataPath: true, MCPResourceMetadataPath: true, AuthServerMetadataPath: true,
	OAuthRegisterPath: true, OAuthAuthorizePath: true, OAuthStatusPath: true, OAuthTokenPath: true,
}

// IsOAuthPath reports whether path, without its query, is one of them, or
// the discovery document of a plugin's own MCP server.
func IsOAuthPath(path string) bool {
	if oauthPaths[path] {
		return true
	}
	rest, ok := strings.CutPrefix(path, ResourceMetadataPath)
	_, plugin := MCPPluginOf(rest)
	return ok && plugin
}
