//go:build unix

package claude

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/repogoapp/host/internal/clitool"
)

func settingsOf(t *testing.T, path string) map[string]any {
	t.Helper()
	var doc map[string]any
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &doc) != nil {
		t.Fatalf("settings %s: %v", raw, err)
	}
	return doc
}

func TestAPIKeyHelperKeepsTheOtherSettings(t *testing.T) {
	config := t.TempDir()
	settings := filepath.Join(config, "settings.json")
	os.WriteFile(settings, []byte(`{"model":"opus","hooks":{"Stop":[]}}`), 0o640)
	dotenv := filepath.Join(t.TempDir(), "it's", "claude.env")
	use := clitool.KeyUse{Config: config, File: dotenv, Value: "sk-ant-test"}

	if usesAPIKeyHelper(config) {
		t.Fatal("in use before it was set")
	}
	for range 2 { // the second is a no-op
		if err := useAPIKey(context.Background(), use); err != nil {
			t.Fatal(err)
		}
	}
	doc := settingsOf(t, settings)
	if doc["model"] != "opus" || doc["hooks"] == nil || doc["apiKeyHelper"] != keyHelper(keyPath(dotenv)) {
		t.Fatalf("settings = %v", doc)
	}
	if info, _ := os.Stat(settings); info.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %v", info.Mode().Perm())
	}
	if info, _ := os.Stat(keyPath(dotenv)); info == nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key file = %v", info)
	}
	if !usesAPIKeyHelper(config) {
		t.Fatal("not in use after it was set")
	}
	if err := forgetAPIKey(context.Background(), use); err != nil {
		t.Fatal(err)
	}
	if doc := settingsOf(t, settings); doc["apiKeyHelper"] != nil || doc["model"] != "opus" {
		t.Fatalf("after forget: %v", doc)
	}
	if _, err := os.Stat(keyPath(dotenv)); err == nil {
		t.Fatal("the key file is still there")
	}
}

// The helper prints the key as saved, whatever it holds: nothing is run.
func TestAPIKeyHelperPrintsTheKeyAndRunsNothing(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	key := "sk;touch " + marker + "$(touch " + marker + ")`touch " + marker + "`"
	use := clitool.KeyUse{Config: t.TempDir(), File: filepath.Join(dir, "a dir", "claude.env"), Value: key}
	if err := useAPIKey(context.Background(), use); err != nil {
		t.Fatal(err)
	}
	helper := settingsOf(t, filepath.Join(use.Config, "settings.json"))["apiKeyHelper"].(string)
	out, err := exec.Command("/bin/sh", "-c", helper).Output()
	if err != nil || string(out) != key {
		t.Fatalf("helper printed %q, %v", out, err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("the key ran as a command")
	}
}

func TestAPIKeyLeavesTheUsersHelper(t *testing.T) {
	config := t.TempDir()
	settings := filepath.Join(config, "settings.json")
	mine := `{"apiKeyHelper":"op read op://vault/anthropic"}`
	os.WriteFile(settings, []byte(mine), 0o600)
	use := clitool.KeyUse{Config: config, File: filepath.Join(t.TempDir(), "claude.env"), Value: "sk"}

	if err := useAPIKey(context.Background(), use); err != errOtherHelper {
		t.Fatalf("use = %v, want errOtherHelper", err)
	}
	if err := forgetAPIKey(context.Background(), use); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(settings); string(raw) != mine {
		t.Fatalf("settings changed: %s", raw)
	}
}

func TestAPIKeyNeverRewritesSettingsItCantRead(t *testing.T) {
	config := t.TempDir()
	settings := filepath.Join(config, "settings.json")
	os.WriteFile(settings, []byte(`{"model": `), 0o600)
	if err := useAPIKey(context.Background(), clitool.KeyUse{Config: config, File: filepath.Join(t.TempDir(), "c.env")}); err == nil {
		t.Fatal("wrote over settings it couldn't parse")
	}
	if raw, _ := os.ReadFile(settings); string(raw) != `{"model": ` {
		t.Fatalf("settings changed: %s", raw)
	}
}

// A settings.json linked into dotfiles stays a link; a link to nothing is
// left alone.
func TestAPIKeyKeepsALinkedSettingsFile(t *testing.T) {
	config, dotfiles := t.TempDir(), t.TempDir()
	real := filepath.Join(dotfiles, "claude-settings.json")
	os.WriteFile(real, []byte(`{"model":"opus"}`), 0o600)
	settings := filepath.Join(config, "settings.json")
	os.Symlink(real, settings)
	use := clitool.KeyUse{Config: config, File: filepath.Join(t.TempDir(), "claude.env"), Value: "sk"}

	if err := useAPIKey(context.Background(), use); err != nil {
		t.Fatal(err)
	}
	if dest, err := os.Readlink(settings); err != nil || dest != real {
		t.Fatalf("settings.json is no longer the link: %q, %v", dest, err)
	}
	if settingsOf(t, real)["apiKeyHelper"] == nil {
		t.Fatal("the helper didn't reach the linked file")
	}

	os.Remove(real)
	if err := useAPIKey(context.Background(), use); err == nil {
		t.Fatal("wrote through a link to nothing")
	}
	if _, err := os.Lstat(settings); err != nil {
		t.Fatal("the broken link was replaced or removed")
	}
	if _, err := os.Stat(real); err == nil {
		t.Fatal("made the link's missing file")
	}
}
