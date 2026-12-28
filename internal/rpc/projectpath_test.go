package rpc

import "testing"

func TestAPluginRequestNamesItsProjectByEitherName(t *testing.T) {
	for _, c := range []struct{ path, project, want string }{
		{"/web", "", "/web"}, {"", "/web", "/web"}, {"/web", "/web", "/web"}, {"", "", ""},
	} {
		if got, err := ProjectPath(c.path, c.project); err != nil || got != c.want {
			t.Errorf("ProjectPath(%q, %q) = %q, %v; want %q", c.path, c.project, got, err, c.want)
		}
	}
	if _, err := ProjectPath("/web", "/api"); err == nil {
		t.Error("two different folders were accepted")
	}
}
