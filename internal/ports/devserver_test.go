package ports

import "testing"

// The cases clients test their own copy of the rule with.
func TestDevServer(t *testing.T) {
	for _, c := range []struct {
		port Port
		want bool
	}{
		{Port{Port: 3000, Command: "node", Cwd: "/Users/me/app"}, true},
		{Port{Port: 5000, Command: "ControlCenter", Cwd: "/"}, false},
		{Port{Port: 7000, Command: "rapportd"}, false},
		{Port{Port: 52123, Command: "node", Cwd: "/Users/me/app"}, false},
		{Port{Port: 52123, Portless: "app.localhost"}, true},
		{Port{Port: 8080, Command: "cloudflared", Cwd: "/Users/me/app"}, false},
		{Port{Port: 9344, Command: "Electron", Cwd: "/Users/me/app"}, false},
		{Port{Port: 3000, Command: "electron-vite", Cwd: "/Users/me/app"}, false},
	} {
		if got := devServer(c.port); got != c.want {
			t.Errorf("devServer(%+v) = %v", c.port, got)
		}
	}
}
