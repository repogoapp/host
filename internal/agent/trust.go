package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// A repo's own agent config (hooks, MCP servers, settings) can run code as
// soon as the agent starts in it. A terminal asks to trust a folder first;
// an agent run for the phone never asks, so the host does, with one card for
// every agent, keyed by folder as the agents key their own trust.

// The trust card's options, by id; the answer is the picked id.
const (
	TrustYes = "trust"
	TrustNo  = "reject"
)

// TrustApproval asks as the terminals do: a short title on the bar, and
// what the folder's own config would run, when it has some, in the row's
// details.
func TrustApproval(turnID, agentName, folder string, found []string) Approval {
	var input json.RawMessage
	if len(found) > 0 {
		input, _ = json.Marshal(map[string]any{"settings": found})
	}
	return Approval{
		CallID: "trust:" + turnID, Title: agentName + " may read, edit and run files in " + folder + ". Trust this folder?",
		Kind: "other", Input: input,
		Options: []ApprovalOption{
			{OptionID: TrustYes, Name: "Trust", Kind: "allow_always"},
			{OptionID: TrustNo, Name: "Not now", Kind: "reject_once"},
		},
	}
}

// AskTrust shows the card for the folder key names and reports a Trust. The
// chat's id goes out first, as a phone sees a turn's questions only once it
// knows the chat. A dismissed card, or no one to ask, is a no.
func AskTrust(ctx context.Context, io TurnIO, sessionID, agentName, key string, found []string) bool {
	if io.Ask == nil {
		return false
	}
	if err := io.ReportSession(sessionID, ""); err != nil {
		return false
	}
	answer, err := io.Ask(ctx, TrustApproval(io.TurnID, agentName, filepath.Base(key), found))
	if err != nil {
		return false
	}
	var picked string
	_ = json.Unmarshal(answer, &picked)
	return picked == TrustYes
}

// TrustAnswers is the answers a host keeps until it restarts, by folder:
// a Not now, or a Trust the agent has nowhere to save.
type TrustAnswers struct {
	mu      sync.Mutex
	answers map[string]bool
}

func (a *TrustAnswers) Get(key string) (trusted, answered bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	trusted, answered = a.answers[key]
	return trusted, answered
}

func (a *TrustAnswers) Set(key string, trusted bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.answers == nil {
		a.answers = map[string]bool{}
	}
	a.answers[key] = trusted
}

// ResolvedPath is dir with its symlinks resolved, as the agents key their
// folders, or just cleaned when it can't be.
func ResolvedPath(dir string) string {
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		return real
	}
	return filepath.Clean(dir)
}

// HomeFolder is the user's home, resolved. No agent trusts a record for it,
// which would cover every folder under it.
func HomeFolder() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return ResolvedPath(home)
}

// RepoTop is the folder above dir holding .git, and the main checkout's
// folder: the same one, except in a worktree. Both are empty outside a repo.
func RepoTop(dir string) (top, main string) {
	for dir = ResolvedPath(dir); ; dir = filepath.Dir(dir) {
		info, err := os.Lstat(filepath.Join(dir, ".git"))
		if err == nil {
			if info.IsDir() {
				return dir, dir
			}
			return dir, worktreeMain(dir)
		}
		if parent := filepath.Dir(dir); parent == dir {
			return "", ""
		}
	}
}

// worktreeMain is the main checkout of the worktree at top, whose .git file
// points into the main repo's .git/worktrees; top itself when it isn't one.
func worktreeMain(top string) string {
	data, err := os.ReadFile(filepath.Join(top, ".git"))
	if err != nil {
		return top
	}
	gitDir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
	if !ok {
		return top
	}
	gitDir = strings.TrimSpace(gitDir)
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(top, gitDir)
	}
	common, err := os.ReadFile(filepath.Join(gitDir, "commondir"))
	if err != nil {
		return top // a submodule: its own repo
	}
	commonDir := strings.TrimSpace(string(common))
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(gitDir, commonDir)
	}
	return ResolvedPath(filepath.Dir(filepath.Clean(commonDir)))
}

// TrustKey is the folder a Trust is saved for, as the agents save it: the
// main checkout of dir's repo, or dir itself outside one.
func TrustKey(dir string) string {
	if _, main := RepoTop(dir); main != "" {
		return main
	}
	return ResolvedPath(dir)
}

// TrustedBy reports whether saved, the folders an agent's own file trusts
// (resolved), covers dir as the agents look them up: in a repo, the folders
// from dir up to the repo's top, and a worktree's main checkout; outside
// one, any folder above. A record for the home folder counts for nothing.
func TrustedBy(saved map[string]bool, dir string) bool {
	home := HomeFolder()
	trusted := func(dir string) bool { return dir != home && saved[dir] }
	top, main := RepoTop(dir)
	if main != "" && trusted(main) {
		return true
	}
	for dir = ResolvedPath(dir); ; dir = filepath.Dir(dir) {
		if trusted(dir) {
			return true
		}
		if dir == top {
			return false
		}
		if parent := filepath.Dir(dir); parent == dir {
			return false
		}
	}
}
