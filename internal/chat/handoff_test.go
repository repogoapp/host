package chat_test

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chat"
	"github.com/repogoapp/host/internal/devlog"
	"github.com/repogoapp/host/internal/testwait"
)

func TestHandoffDevLog(t *testing.T) {
	batches := make(chan []byte, 16)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/dev/logs", func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		batches <- data
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	h := openSwitch(t)
	h.deps.Log = slog.New(devlog.Tee(t.Context(), slog.DiscardHandler, server.URL))
	var err error
	h.Service, err = chat.New(h.deps)
	if err != nil {
		t.Fatal(err)
	}
	h.target.start = func(req agent.TurnRequest) error {
		if req.Handoff == nil || !strings.Contains(req.Handoff.Text, "first") || req.Prompt != "continue" {
			t.Error("missing or merged note")
		}
		raw, err := json.Marshal(req)
		if err != nil || strings.Contains(string(raw), "RepoGo handoff") {
			t.Error("note serialized with request")
		}
		req.Handoff.Observe("fake-provider", "accepted")
		return nil
	}
	if _, err := h.change(t.Context(), firstChat, "private-request-key", "continue"); err != nil {
		t.Fatal(err)
	}
	testwait.For(t, "finished handoff", func() bool { return h.mgr.ActiveChats() == 0 })
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	seen := map[string]bool{}
	var trace string
	for len(seen) < 4 {
		select {
		case raw := <-batches:
			for _, private := range []string{"first", "continue", "/srv/demo", "private-request-key", "codex:one", "RepoGo handoff"} {
				if strings.Contains(string(raw), private) {
					t.Fatal("private data in handoff diagnostics")
				}
			}
			var entries []struct {
				Source, Category, Message string
				Metadata                  map[string]any
			}
			if err := json.Unmarshal(raw, &entries); err != nil {
				t.Fatal(err)
			}
			for _, e := range entries {
				if e.Category != "handoff" || e.Source != "host" {
					t.Fatal("wrong dev log routing")
				}
				id, _ := e.Metadata["trace"].(string)
				if id == "" || trace != "" && trace != id {
					t.Fatal("unrelated trace")
				}
				trace = id
				stage := e.Message
				if stage == "progress" {
					stage, _ = e.Metadata["method"].(string)
				}
				if stage == "prepared" && (e.Metadata["included"] != float64(1) || e.Metadata["mode"] != "fresh") {
					t.Fatal("incorrect context stats")
				}
				seen[stage] = true
			}
		case <-timer.C:
			t.Fatalf("missing log stages: %v", seen)
		}
	}
	for _, stage := range []string{"prepared", "dispatch", "fake-provider", "turn"} {
		if !seen[stage] {
			t.Fatal(stage)
		}
	}
}
