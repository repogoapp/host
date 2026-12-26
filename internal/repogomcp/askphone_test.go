package repogomcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/approvals"
	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/emit"
	"github.com/repogoapp/host/internal/store"
)

type nopSink struct{}

func (nopSink) To(device.ID, emit.Event) error { return nil }
func (nopSink) All(emit.Event)                 {}

// An outside app's ask-first call reaches the phone with the app's name and
// the method's question, and comes back as plugins.go's approve reads a chat's.
func TestAskPhone(t *testing.T) {
	notified := make(chan approvals.Approval, 1)
	saved, err := approvals.OpenStore(filepath.Join(t.TempDir(), "approvals.db"), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { saved.Close() })
	svc := approvals.New(approvals.Config{
		Events: nopSink{}, Notify: func(a approvals.Approval) { notified <- a }, Store: saved,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	s := &Server{cfg: Config{Approvals: svc}}
	tok := store.MCPToken{ID: "t1", Name: "Claude"}
	asked := agent.Approval{Title: "Ring Ada?", Input: json.RawMessage(`{"method":"lab.ring","input":{"name":"Ada"}}`)}

	for allow, want := range map[bool]string{true: approveYesID, false: approveNoID} {
		got := make(chan json.RawMessage, 1)
		go func() { answer, _ := s.askPhone(context.Background(), tok, asked); got <- answer }()
		a := <-notified
		if a.Asker != "Claude" || a.Title != "Ring Ada?" || a.Method != "lab.ring" || string(a.Input) != `{"name":"Ada"}` {
			t.Fatalf("the phone saw %+v", a)
		}
		option := map[bool]string{true: "allow", false: "deny"}[allow]
		if _, err := svc.Answer("phone", approvals.AnswerParams{ID: a.ID, Option: option}); err != nil {
			t.Fatal(err)
		}
		var picked string
		_ = json.Unmarshal(<-got, &picked)
		if picked != want {
			t.Fatalf("allow %v answered %q", allow, picked)
		}
	}

	// The app gave up: the question leaves the phone, and nothing runs.
	ctx, cancel := context.WithCancel(context.Background())
	errs := make(chan error, 1)
	go func() { _, err := s.askPhone(ctx, tok, asked); errs <- err }()
	<-notified
	cancel()
	if err := <-errs; !errors.Is(err, context.Canceled) || len(svc.List("").Approvals) != 0 {
		t.Fatalf("a cancelled call: %v, open %d", err, len(svc.List("").Approvals))
	}
}

// Outside apps hear in plain words why a call didn't run, never to draw a
// RepoGo button; only a yes runs it.
func TestOutsideOutcome(t *testing.T) {
	ran := false
	run := func() toolResult { ran = true; return succeeded("ok") }
	for _, outcome := range []approveAnswer{approveNo, approveTimedOut, approveUnanswered} {
		got := outsideOutcome(outcome, run, "lab.ring", "Ring Ada?")
		if !got.IsError || strings.Contains(got.Content[0].Text, "Button") {
			t.Errorf("outcome %v: %+v", outcome, got)
		}
	}
	if ran {
		t.Fatal("a no ran the method")
	}
	if outsideOutcome(approveYes, run, "lab.ring", "Ring Ada?"); !ran {
		t.Fatal("a yes didn't run it")
	}
}
