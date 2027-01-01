package grok

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agentusage"
	"github.com/repogoapp/host/internal/binfetch"
	"github.com/repogoapp/host/internal/clitool"
	"github.com/repogoapp/host/internal/session"
)

// REPOGO_GROK_LIVE=1 runs these against this machine's own grok and xAI
// account. The install test puts the real CLI in place as the phone's
// Install button does; the rest need it signed in (grok login, or Sign in
// from the phone) and skip until it is.

func live(t *testing.T) *slog.Logger {
	t.Helper()
	if os.Getenv("REPOGO_GROK_LIVE") != "1" {
		t.Skip("REPOGO_GROK_LIVE=1 runs it against this machine's grok")
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// TestLiveGrokInstall installs grok from npm's registry through the host's
// inventory, verified, unless it's already here, and checks it runs.
func TestLiveGrokInstall(t *testing.T) {
	log := live(t)
	if err := binfetch.OnPath(); err != nil {
		t.Fatal(err)
	}
	p := New(agent.Dependencies{Context: t.Context(), Log: log})
	defer p.Close()
	in := clitool.NewInventory(nil, log)
	in.Tools = []clitool.Tool{p.Definition().Tool}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()
	res, err := in.Install(ctx, string(agent.KindGrok))
	if err != nil || !res.OK {
		t.Fatalf("install %+v %v", res, err)
	}
	got, _ := in.Get(ctx, string(agent.KindGrok))
	t.Logf("installed %s (latest %s), signed in %v, can update %v", got.Version, got.Latest, got.Authed, got.CanUpdate)
	if got.Status == "behind" && got.CanUpdate {
		if res := in.Update(ctx, string(agent.KindGrok)); !res.OK {
			t.Fatalf("update %+v", res)
		}
		got, _ = in.Get(ctx, string(agent.KindGrok))
		t.Logf("updated to %s", got.Version)
	}
	if got.Status != "current" {
		t.Errorf("status %q: %s of %s", got.Status, got.Version, got.Latest)
	}
	out, err := exec.CommandContext(ctx, executable(), "--version").Output()
	if err != nil || !strings.HasPrefix(string(out), "grok ") {
		t.Fatalf("grok --version %q %v", out, err)
	}
	if err := p.Available(); err != nil {
		t.Fatal(err)
	}
}

// signedInOrSkip skips a test that needs xAI until grok is signed in.
func signedInOrSkip(t *testing.T, p *Provider) {
	t.Helper()
	if _, err := exec.LookPath(executable()); err != nil {
		t.Skip("grok isn't installed: run TestLiveGrokInstall first")
	}
	if ok, _, _ := signedIn(p.home); !ok {
		t.Skip("grok isn't signed in: run `grok login --device-code` or Sign in from the phone, then run again")
	}
}

// TestLiveGrok runs the signed-in grok: the catalog, a turn, an edit it
// asks about, a message sent during a turn, and the account's limits.
func TestLiveGrok(t *testing.T) {
	log := live(t)
	p := New(agent.Dependencies{Root: t.TempDir(), State: t.TempDir(), Context: t.Context(), Log: log})
	defer p.Close()
	// The test host's own folder holds no credentials; read the user's.
	user := New(agent.Dependencies{Context: t.Context(), Log: log})
	defer user.Close()
	signedInOrSkip(t, user)
	if err := p.Available(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	defer cancel()

	start := time.Now()
	catalog, err := p.Catalog(ctx)
	if err != nil || len(catalog.Models) == 0 || catalog.DefaultModel == "" {
		t.Fatalf("catalog %+v %v", catalog, err)
	}
	for _, m := range catalog.Models {
		t.Logf("model %s %q efforts %v (default %q)", m.ID, m.Name, m.Efforts, m.DefaultEffort)
	}
	t.Logf("catalog in %s", time.Since(start).Round(time.Millisecond))

	dir := t.TempDir()
	run := func(req agent.TurnRequest, turnID string, during func(chat string)) (string, []agent.Approval, string, agent.Result) {
		var mu sync.Mutex
		var text strings.Builder
		var asked []agent.Approval
		var chat string
		var once sync.Once
		io := agent.TurnIO{TurnID: turnID,
			Emit: func(e agent.Event) {
				mu.Lock()
				defer mu.Unlock()
				if e.Kind == agent.EventText {
					text.WriteString(e.Text)
					if during != nil {
						once.Do(func() { go during(agent.ChatID(agent.KindGrok, chat)) })
					}
				}
			},
			Session: func(id, _ string) error { mu.Lock(); chat = id; mu.Unlock(); return nil },
			Ask: func(_ context.Context, a agent.Approval) (json.RawMessage, error) {
				mu.Lock()
				asked = append(asked, a)
				mu.Unlock()
				// The trust card and the tool's own options both lead with allow.
				raw, _ := json.Marshal(a.Options[0].OptionID)
				return raw, nil
			},
		}
		result, err := p.Send(ctx, req, io)
		if err != nil {
			t.Fatalf("%s: %v", req.Prompt, err)
		}
		mu.Lock()
		defer mu.Unlock()
		return text.String(), asked, chat, result
	}

	text, _, chat, result := run(agent.TurnRequest{Cwd: dir, Agent: agent.KindGrok, Prompt: "Reply with the single word: pong"}, "t1", nil)
	t.Logf("pong: %q stop %q usage %+v", text, result.StopReason, result.Usage)
	if !strings.Contains(strings.ToLower(text), "pong") {
		t.Fatalf("text %q", text)
	}
	if u := result.Usage; u == nil || u.OutputTokens == 0 || u.ContextUsed == 0 || u.ContextSize == 0 {
		t.Errorf("no tokens read: %+v", u)
	}

	text, asked, _, _ := run(agent.TurnRequest{Cwd: dir, Agent: agent.KindGrok, SessionID: chat,
		Prompt: "Create a file named hi.txt containing hi, then say done."}, "t2", nil)
	var edits []agent.Approval
	for _, a := range asked {
		if !strings.HasPrefix(a.CallID, "trust:") {
			edits = append(edits, a)
		}
	}
	if len(edits) == 0 {
		t.Fatalf("the edit wasn't asked about; text %q", text)
	}
	t.Logf("asked %q kind %q options %v", edits[0].Title, edits[0].Kind, edits[0].Options)
	if raw, err := os.ReadFile(filepath.Join(dir, "hi.txt")); err != nil || strings.TrimSpace(string(raw)) != "hi" {
		t.Fatalf("hi.txt %q %v", raw, err)
	}

	steered := make(chan error, 1)
	text, _, _, result = run(agent.TurnRequest{Cwd: dir, Agent: agent.KindGrok, SessionID: chat,
		Prompt: "Count from 1 to 80, one number per line, nothing else."}, "t3", func(key string) {
		steered <- p.Steer(ctx, "t3", "m1", agent.TurnRequest{ChatID: key, Prompt: "Also: after the last number, write a line that says BANANA."})
	})
	if err := <-steered; err != nil {
		t.Fatalf("steer: %v", err)
	}
	t.Logf("steered usage %+v", result.Usage)
	if !strings.Contains(text, "BANANA") {
		t.Fatalf("the steer wasn't followed: %q", text[max(0, len(text)-200):])
	}

	usage := user.Usage(ctx, agentusage.Usage{})
	t.Logf("limits %+v", usage)
	if !usage.Available || len(usage.Windows) == 0 {
		t.Errorf("no limits read")
	}
}

// TestLiveGrokHistory lists this machine's own grok sessions as the chat
// list would, reads the newest, and logs one row per tool kind.
func TestLiveGrokHistory(t *testing.T) {
	log := live(t)
	p := New(agent.Dependencies{Context: t.Context(), Log: log})
	defer p.Close()
	metas, err := p.Sessions().List()
	if err != nil {
		t.Fatal(err)
	}
	if len(metas) == 0 {
		t.Skip("grok has no sessions of its own here")
	}
	seen := map[string]bool{}
	for _, m := range metas {
		t.Logf("%s %q in %s (%s)", m.ID, m.Title, m.Cwd, m.Model)
		events, err := session.ReadAll(m, p.Sessions())
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			if e.Kind != agent.EventToolCall {
				continue
			}
			row := p.ToolRow(*e.Tool)
			if key := string(row.Kind) + " " + e.Tool.Name; !seen[key] {
				seen[key] = true
				t.Log(e.Tool.Name + " → " + string(row.Kind) + " | " + row.Labels.Completed + " | file " + row.File)
			}
		}
	}
}

// TestLiveGrokSignInCode starts the phone's Sign in on this machine's grok
// and reads xAI's page and code from it, then cancels: confirming it is the
// owner's step in a browser.
func TestLiveGrokSignInCode(t *testing.T) {
	log := live(t)
	p := New(agent.Dependencies{Context: t.Context(), Log: log})
	defer p.Close()
	if _, err := exec.LookPath(executable()); err != nil {
		t.Skip("grok isn't installed: run TestLiveGrokInstall first")
	}
	in := clitool.NewInventory(nil, log)
	defer in.Close()
	in.Tools = []clitool.Tool{p.Definition().Tool}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	code, err := in.LoginStart(ctx, string(agent.KindGrok))
	defer in.LoginCancel(string(agent.KindGrok))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(code.URL, "https://accounts.x.ai/") || code.UserCode == "" || code.Style != "device" {
		t.Fatalf("code %+v", code)
	}
	t.Logf("page %s, code %s", code.URL, code.UserCode)
}

// TestLiveGrokUsage reads the account's credit window as the limits sheet
// does, signing in with grok's saved token first.
func TestLiveGrokUsage(t *testing.T) {
	log := live(t)
	user := New(agent.Dependencies{Context: t.Context(), Log: log})
	defer user.Close()
	signedInOrSkip(t, user)
	got := user.Usage(t.Context(), agentusage.Usage{})
	if !got.Available || len(got.Windows) != 1 || got.Windows[0].ResetsAt == 0 {
		t.Fatalf("usage %+v", got)
	}
	t.Logf("%s: %s %.1f%% used, resets %s", got.Plan, got.Windows[0].Label, got.Windows[0].UsedPercent,
		time.Unix(got.Windows[0].ResetsAt, 0).Format(time.RFC3339))
}
