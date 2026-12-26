package approvals

import (
	"context"
	"time"
)

// AskParams is a plugin's own question, from its `ctx.ask`: what it asks, the
// answers it offers and the card it shows.
type AskParams struct {
	Title   string   `json:"title"`
	Options []Option `json:"options,omitempty"`
	Card    string   `json:"card,omitempty"`
	// Path is the project the plugin's call is for.
	Path string `json:"path,omitempty"`
	// TimeoutMS is how long to wait for an answer; ten minutes when left out,
	// a day at most.
	TimeoutMS int64 `json:"timeout_ms,omitempty"`
}

const (
	defaultWait = 10 * time.Minute
	longestWait = 24 * time.Hour
)

// AskPlugin uses the host's plugin identity for both attribution and the
// open-question limit. to is the device whose tap the plugin is running for,
// which alone is asked; empty asks every device.
func (s *Service) AskPlugin(ctx context.Context, plugin, to string, a AskParams) (Answer, error) {
	// Capped as milliseconds: a huge count would overflow as a Duration.
	wait := time.Duration(min(a.TimeoutMS, longestWait.Milliseconds())) * time.Millisecond
	if wait <= 0 {
		wait = defaultWait
	}
	return s.Ask(ctx, Approval{
		Title: a.Title, Asker: plugin, Path: a.Path, Options: a.Options, Card: a.Card, From: "plugin:" + plugin, To: to,
	}, wait)
}
