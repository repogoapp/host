package codex

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/clitool"
)

// Codex takes a saved API key through its own `codex login --with-api-key`,
// which reads the key on stdin and keeps it in auth.json. It keeps one
// sign-in, so this replaces a ChatGPT one, as running the command would.

func apiKey() *clitool.APIKey {
	return &clitool.APIKey{Name: "OPENAI_API_KEY", Use: useAPIKey, Forget: forgetAPIKey}
}

// errRefused is Codex turning the key down. Its own output is never passed
// on: it could quote what was typed.
var errRefused = errors.New("Codex didn't accept this key")

func useAPIKey(ctx context.Context, k clitool.KeyUse) error {
	if err := runCodex(ctx, k, k.Value, "login", "--with-api-key"); err != nil {
		return errRefused
	}
	return nil
}

// forgetAPIKey signs Codex out only while it's signed in with a key, never a
// ChatGPT sign-in the user made since. A key Codex keeps in the system's
// keychain instead of auth.json isn't seen here, and stays.
func forgetAPIKey(ctx context.Context, k clitool.KeyUse) error {
	var auth struct {
		Mode string `json:"auth_mode"`
		Key  string `json:"OPENAI_API_KEY"`
	}
	raw, err := os.ReadFile(filepath.Join(k.Config, "auth.json"))
	if err != nil || json.Unmarshal(raw, &auth) != nil || k.Binary == "" {
		return nil
	}
	if auth.Mode != "apikey" && (auth.Mode != "" || auth.Key == "") {
		return nil
	}
	if err := runCodex(ctx, k, "", "logout"); err != nil {
		return errors.New("Codex couldn't sign out of the key")
	}
	return nil
}

// runCodex runs Codex on the config folder the host reads, not whatever
// CODEX_HOME the host was started with.
func runCodex(ctx context.Context, k clitool.KeyUse, stdin string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, k.Binary, args...)
	cmd.Env = append(os.Environ(), "NO_COLOR=1", "CODEX_HOME="+k.Config)
	cmd.Stdin = strings.NewReader(stdin)
	return cmd.Run()
}
