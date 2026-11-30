package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/repogoapp/host/internal/apphome"
	"github.com/repogoapp/host/internal/clitool"
)

// Claude takes a saved API key through an apiKeyHelper in its settings.json:
// `cat` of a file holding the key alone, beside the saved dotenv. Nothing is
// sourced or parsed by a shell, so no key can run as a command, and the key
// stays out of every process's environment and out of settings.json.

// apiKey is nil on Windows, where how Claude runs a helper isn't known here.
func apiKey() *clitool.APIKey {
	if runtime.GOOS == "windows" {
		return nil
	}
	return &clitool.APIKey{Name: "ANTHROPIC_API_KEY", Use: useAPIKey, Forget: forgetAPIKey, InUse: usesAPIKeyHelper}
}

// keyPath is the file holding the key alone, beside the dotenv it's saved in.
func keyPath(dotenv string) string { return strings.TrimSuffix(dotenv, ".env") + ".key" }

// keyHelper is the apiKeyHelper that prints the key in file.
func keyHelper(file string) string { return "cat " + shellQuote(file) }

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// errOtherHelper is a helper the user set, which the host never replaces.
var errOtherHelper = errors.New("Claude already gets its key from an apiKeyHelper in settings.json; remove it there to use this key")

func useAPIKey(_ context.Context, k clitool.KeyUse) error {
	path, err := settingsPath(k.Config)
	if err != nil {
		return err
	}
	doc, err := readSettings(path)
	if err != nil {
		return err
	}
	key := keyPath(k.File)
	want := keyHelper(key)
	if have := helperOf(doc); have != "" && have != want {
		return errOtherHelper
	}
	if err := apphome.WriteFile(key, []byte(k.Value), 0o600); err != nil {
		return err
	}
	if helperOf(doc) == want {
		return nil
	}
	raw, _ := json.Marshal(want)
	doc["apiKeyHelper"] = raw
	if err := writeSettings(path, doc); err != nil {
		os.Remove(key)
		return err
	}
	return nil
}

// forgetAPIKey removes the helper only when it's the one useAPIKey set, and
// the key file with it.
func forgetAPIKey(_ context.Context, k clitool.KeyUse) error {
	key := keyPath(k.File)
	defer os.Remove(key)
	path, err := settingsPath(k.Config)
	if err != nil {
		return err
	}
	doc, err := readSettings(path)
	if err != nil {
		return err
	}
	if helperOf(doc) != keyHelper(key) {
		return nil
	}
	delete(doc, "apiKeyHelper")
	return writeSettings(path, doc)
}

func usesAPIKeyHelper(config string) bool {
	path, err := settingsPath(config)
	if err != nil {
		return false
	}
	doc, err := readSettings(path)
	return err == nil && helperOf(doc) != ""
}

func helperOf(doc map[string]json.RawMessage) string {
	var helper string
	if raw, ok := doc["apiKeyHelper"]; ok {
		json.Unmarshal(raw, &helper)
	}
	return helper
}

// settingsPath is settings.json, or the file it links to, so a write keeps
// a dotfiles link in place. A link to nothing is refused rather than
// replaced: its file may be on a drive not mounted yet.
func settingsPath(config string) (string, error) {
	path := filepath.Join(config, "settings.json")
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&fs.ModeSymlink == 0 {
		return path, nil
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("%s links to a file that isn't there, so it's left as it is", path)
	}
	return real, nil
}

// readSettings is settings.json by its top-level keys, kept as they are; a
// missing file is empty, and one that doesn't parse is never rewritten.
func readSettings(path string) (map[string]json.RawMessage, error) {
	doc := map[string]json.RawMessage{}
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return doc, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
		return nil, fmt.Errorf("can't read %s, so it's left as it is: %v", path, err)
	}
	return doc, nil
}

// writeSettings saves doc, keeping the mode the user gave the file.
func writeSettings(path string, doc map[string]json.RawMessage) error {
	perm := os.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		perm = info.Mode().Perm()
	}
	return apphome.WriteJSON(path, doc, perm)
}
