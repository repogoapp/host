package grok

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/notify"
)

// grok reads every JSON file in ~/.grok/hooks as a hooks file, in Claude
// Code's shape: {"hooks": {Event: [{"matcher", "hooks": [handlers]}]}}. RepoGo
// keeps its own file there, repogo.json, so no file of the user's is edited.
// Its handlers print nothing, which grok reads as letting a tool run.

// hookFile is RepoGo's file in the hooks folder.
const hookFile = "repogo.json"

// hookEvents are the events whose status the host reads. grok sends no
// event for its approval prompt, so a chat waiting on one shows as working.
var hookEvents = []string{
	"SessionStart", "UserPromptSubmit", "PreToolUse", "PostToolUse", "PostToolUseFailure",
	"Notification", "Stop", "StopFailure", "StopCancelled",
}

// hookTimeout caps a handler, in seconds; the helper is a few shell builtins.
const hookTimeout = 5

// helperName is the helper's file name, in every handler RepoGo writes.
const helperName = "repogo-notify"

// Hooks edits RepoGo's hooks file in Dir, grok's hooks folder. Home is grok's
// own folder: without it grok isn't here, and no hooks file is made for it.
type Hooks struct{ Dir, Home string }

func (Hooks) Kind() agent.Kind { return agent.KindGrok }

func (h Hooks) path() string { return filepath.Join(h.Dir, hookFile) }

// Hooks wires the helper into grok's hooks folder.
func (p *Provider) Hooks() notify.Provider {
	return Hooks{Dir: filepath.Join(p.home, "hooks"), Home: p.home}
}

// command runs the helper for one event, except in a chat RepoGo runs: the
// host follows those itself, under its own id for the chat.
func command(helper, event string) string {
	return fmt.Sprintf(`[ "$%s" = %s ] || '%s' %s %s`, notify.OriginEnv, notify.OriginApp,
		strings.ReplaceAll(helper, "'", `'\''`), agent.KindGrok, event)
}

// file is RepoGo's hooks file for helper: every event, every tool.
func file(helper string) map[string]any {
	events := map[string]any{}
	for _, event := range hookEvents {
		handler := map[string]any{"type": "command", "command": command(helper, event), "timeout": hookTimeout}
		events[event] = []any{map[string]any{"matcher": "", "hooks": []any{handler}}}
	}
	return map[string]any{"hooks": events}
}

// Status reads RepoGo's file without changing it: installed when it runs
// this helper for every event, a conflict when a file of that name is
// someone else's or isn't JSON.
func (h Hooks) Status() notify.AgentStatus {
	st := notify.AgentStatus{Agent: string(agent.KindGrok), ConfigPath: h.path()}
	raw, err := os.ReadFile(h.path())
	if errors.Is(err, os.ErrNotExist) {
		return st
	}
	if err != nil {
		st.Conflict = err.Error()
		return st
	}
	var f struct {
		Hooks map[string]json.RawMessage `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		st.Conflict = fmt.Sprintf("%s isn't JSON: %v", h.path(), err)
		return st
	}
	if !strings.Contains(string(raw), helperName) {
		st.Conflict = h.path() + " isn't RepoGo's"
		return st
	}
	st.Installed = true
	for _, event := range hookEvents {
		if !strings.Contains(string(f.Hooks[event]), helperName) {
			st.Installed = false
		}
	}
	return st
}

// Ensure writes RepoGo's file; on a machine where grok has never run it does
// nothing.
func (h Hooks) Ensure(helper string) (notify.AgentStatus, error) {
	if st := h.Status(); st.Installed || st.Conflict != "" {
		return st, nil
	}
	if _, err := os.Stat(h.Home); err != nil {
		return h.Status(), nil
	}
	raw, err := json.MarshalIndent(file(helper), "", "  ")
	if err != nil {
		return notify.AgentStatus{}, err
	}
	if err := h.write(append(raw, '\n')); err != nil {
		return notify.AgentStatus{}, err
	}
	return h.Status(), nil
}

// Remove deletes RepoGo's file, leaving one that isn't RepoGo's.
func (h Hooks) Remove(string) error {
	raw, err := os.ReadFile(h.path())
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !strings.Contains(string(raw), helperName) {
		return nil
	}
	return os.Remove(h.path())
}

// write replaces the file in one rename, so grok never reads half of it.
func (h Hooks) write(raw []byte) error {
	if err := os.MkdirAll(h.Dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(h.Dir, ".repogo-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), h.path())
}

// HookStatus maps a grok hook event to a chat status. A Notification's type
// says what it waits on.
func (Hooks) HookStatus(event, notification, tool string) agent.ChatStatus {
	switch event {
	case "SessionStart", "UserPromptSubmit", "PostToolUse", "PostToolUseFailure":
		return agent.ChatWorking
	case "PreToolUse":
		if tool == questionTool {
			return agent.ChatAwaitingUser
		}
		return agent.ChatWorking
	case "Notification":
		if notification == "permission_prompt" {
			return agent.ChatAwaitingApproval
		}
		return agent.ChatUnknown
	case "Stop":
		return agent.ChatCompleted
	case "StopFailure":
		return agent.ChatFailed
	case "StopCancelled":
		return agent.ChatInterrupted
	}
	return agent.ChatUnknown
}

// Displays is false: grok has no hook that streams a turn's text.
func (Hooks) Displays() bool { return false }
