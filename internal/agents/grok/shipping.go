package grok

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/repogoapp/host/internal/shipping"
)

// grok logs each model call it makes in a session's updates.jsonl as a
// response_completed update with the call's tokens, but not its model. The
// model is the summary's beside it, and any model switch the log records
// after; chat_history.jsonl and the other files beside it bill nothing.

// UsageRoots is where the usage ledger finds grok's sessions, the terminal's
// and RepoGo's alike.
func (p *Provider) UsageRoots() []string { return []string{filepath.Join(p.home, "sessions")} }

// NewUsageParser is unused: the ledger asks NewFileUsageParser, which knows
// the session by its folder.
func (p *Provider) NewUsageParser() func([]byte) *shipping.Record {
	return func([]byte) *shipping.Record { return nil }
}

// NewFileUsageParser reads one session's log, following its model.
func (p *Provider) NewFileUsageParser(path string) func([]byte) *shipping.Record {
	if filepath.Base(path) != updatesFile {
		return func([]byte) *shipping.Record { return nil }
	}
	dir := filepath.Dir(path)
	session, cwd, model := filepath.Base(dir), "", ""
	var summary struct {
		Info struct {
			Cwd string `json:"cwd"`
		} `json:"info"`
		CurrentModelID string `json:"current_model_id"`
	}
	if raw, err := os.ReadFile(filepath.Join(dir, "summary.json")); err == nil && json.Unmarshal(raw, &summary) == nil {
		cwd, model = summary.Info.Cwd, summary.CurrentModelID
	}
	return func(line []byte) *shipping.Record {
		if !bytes.Contains(line, responseCompleted) && !bytes.Contains(line, modelChange) {
			return nil
		}
		rec, switched := parseCall(line, session, cwd, model)
		if switched != "" {
			model = switched
		}
		return rec
	}
}

// responseCompleted is in every line that is a model call; modelChange in
// one that may switch the model.
var (
	responseCompleted = []byte(`"response_completed"`)
	modelChange       = []byte(`"config_option_update"`)
)

// parseCall is one model call's tokens, or the model a line switches to.
// grok counts cached input and cache writes apart from the rest of the
// input, as the Messages API does.
func parseCall(line []byte, session, cwd, model string) (*shipping.Record, string) {
	var l struct {
		Timestamp   int64 `json:"timestamp"`
		TimestampUS int64 `json:"timestamp_us"`
		Params      struct {
			Update struct {
				SessionUpdate string `json:"sessionUpdate"`
				MessageID     string `json:"message_id"`
				Usage         *struct {
					Input      any `json:"input_tokens"`
					Output     any `json:"output_tokens"`
					CacheRead  any `json:"cache_read_input_tokens"`
					CacheWrite any `json:"cache_creation_input_tokens"`
					Reasoning  any `json:"reasoning_tokens"`
				} `json:"usage"`
				ConfigOptions []struct {
					Category     string `json:"category"`
					CurrentValue string `json:"currentValue"`
				} `json:"configOptions"`
			} `json:"update"`
		} `json:"params"`
	}
	if json.Unmarshal(line, &l) != nil {
		return nil, ""
	}
	u := l.Params.Update
	if u.SessionUpdate == "config_option_update" {
		for _, o := range u.ConfigOptions {
			if o.Category == "model" && o.CurrentValue != "" {
				return nil, o.CurrentValue
			}
		}
		return nil, ""
	}
	if u.SessionUpdate != "response_completed" || u.Usage == nil {
		return nil, ""
	}
	ts := l.TimestampUS / 1000
	if ts == 0 {
		ts = l.Timestamp * 1000
	}
	tokens := shipping.Tokens{
		Uncached:  shipping.Positive(u.Usage.Input),
		Cached:    shipping.Positive(u.Usage.CacheRead),
		Creation:  shipping.Positive(u.Usage.CacheWrite),
		Output:    shipping.Positive(u.Usage.Output),
		Reasoning: shipping.Positive(u.Usage.Reasoning),
	}
	if ts == 0 || tokens == (shipping.Tokens{}) {
		return nil, ""
	}
	rec := &shipping.Record{Session: session, Cwd: cwd, TimestampMs: ts, Model: model, Tokens: tokens}
	if u.MessageID != "" {
		rec.Key = "grok:" + u.MessageID
	}
	return rec, ""
}
