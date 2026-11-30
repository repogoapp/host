//go:build unix

package codex

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/repogoapp/host/internal/clitool"
)

// fakeCodex records each run's CODEX_HOME, arguments and stdin in log, and
// fails with output that quotes its stdin when fail.
func fakeCodex(t *testing.T, fail bool) (binary, log string) {
	dir := t.TempDir()
	binary, log = filepath.Join(dir, "codex"), filepath.Join(dir, "log")
	script := "#!/bin/sh\nprintf '%s|%s|' \"$CODEX_HOME\" \"$*\" >> " + log + "\nin=$(cat)\nprintf '%s\\n' \"$in\" >> " + log + "\n"
	if fail {
		script += "echo \"error: bad key $in\" >&2\nexit 1\n"
	}
	if err := os.WriteFile(binary, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return binary, log
}

func TestAPIKeyLogsInOnStdinInItsHome(t *testing.T) {
	binary, log := fakeCodex(t, false)
	config := t.TempDir()
	if err := useAPIKey(context.Background(), clitool.KeyUse{Binary: binary, Config: config, Value: "sk-proj-test"}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(log); string(got) != config+"|login --with-api-key|sk-proj-test\n" {
		t.Fatalf("ran %q", got)
	}
}

func TestARefusedKeyIsNotQuoted(t *testing.T) {
	binary, _ := fakeCodex(t, true)
	err := useAPIKey(context.Background(), clitool.KeyUse{Binary: binary, Config: t.TempDir(), Value: "sk-proj-test"})
	if err == nil || strings.Contains(err.Error(), "sk-proj-test") {
		t.Fatalf("use = %v; want a refusal without the key", err)
	}
}

func TestForgetSignsOutOnlyAKeySignIn(t *testing.T) {
	for _, c := range []struct {
		auth    string
		signOut bool
	}{
		{`{"auth_mode":"apikey","OPENAI_API_KEY":"sk"}`, true},
		{`{"OPENAI_API_KEY":"sk","tokens":null}`, true},
		{`{"auth_mode":"chatgpt","OPENAI_API_KEY":null,"tokens":{}}`, false},
		{`{"tokens":{}}`, false},
	} {
		binary, log := fakeCodex(t, false)
		config := t.TempDir()
		os.WriteFile(filepath.Join(config, "auth.json"), []byte(c.auth), 0o600)
		if err := forgetAPIKey(context.Background(), clitool.KeyUse{Binary: binary, Config: config}); err != nil {
			t.Fatal(err)
		}
		got, _ := os.ReadFile(log)
		if strings.Contains(string(got), "|logout|") != c.signOut {
			t.Errorf("%s: ran %q, sign out %v", c.auth, got, c.signOut)
		}
	}
	// Uninstalled: nothing to run, and nothing fails.
	config := t.TempDir()
	os.WriteFile(filepath.Join(config, "auth.json"), []byte(`{"auth_mode":"apikey"}`), 0o600)
	if err := forgetAPIKey(context.Background(), clitool.KeyUse{Config: config}); err != nil {
		t.Fatal(err)
	}
}
