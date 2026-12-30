package chat

import (
	"errors"
	"slices"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/chatswitch"
	"github.com/repogoapp/host/internal/store"
)

// Reuse the exact reads about to be checked by CommitSwitch. A fresh
// replacement takes the same history as the session that never started.
func (s *Service) handoff(ranges []store.ChatSession, src map[store.ChatID]store.Entry, target agent.Kind, resume store.ChatID, replacing bool, started time.Time, trace string) (*agent.Handoff, error) {
	build := time.Now()
	events, err := store.VisitEvents(ranges, src)
	if err != nil {
		return nil, err
	}
	if replacing {
		ranges = ranges[:len(ranges)-1]
	}
	forked, err := s.d.Cache.ForkedVisits(ranges[0])
	if err != nil {
		return nil, err
	}
	in := chatswitch.Input{Resume: string(resume)}
	if s.d.Redact != nil {
		in.Mask = s.d.Redact.Text
	}
	// A copied session that no range names remembers its agent's last visit
	// from before the fork.
	remembered := -1
	if resume != "" && !slices.ContainsFunc(ranges, func(r store.ChatSession) bool { return r.Session == resume }) {
		remembered = lastVisit(ranges[0].Before, target)
	}
	for i, visit := range forked {
		end := len(visit)
		r := chatswitch.Range{Agent: ranges[0].Session.Kind(), End: &end, Events: visit}
		if i < len(ranges[0].Before) {
			r.Agent = ranges[0].Before[i]
		}
		if i == remembered {
			r.Session = string(resume)
		}
		in.Ranges = append(in.Ranges, r)
	}
	for i, r := range ranges {
		in.Ranges = append(in.Ranges, chatswitch.Range{Session: string(r.Session), Agent: r.Session.Kind(),
			Start: r.StartIndex, End: r.EndIndex, Events: events[i]})
	}
	note, err := chatswitch.BuildContext(in)
	if err != nil {
		return nil, store.ErrBoundary
	}
	h := &agent.Handoff{Text: note.Text, Lookup: note.Lookup}
	if s.d.Log != nil {
		mode := "fresh"
		if resume != "" {
			mode = "resume"
		} else if replacing {
			mode = "recovery"
		}
		log := s.d.Log.With("trace", trace, "from", string(ranges[len(ranges)-1].Session.Kind()), "to", string(target), "mode", mode, "position", len(ranges))
		log.Debug("handoff: prepared", "ranges", note.Ranges, "available", note.Available, "included", note.Included,
			"inline_bytes", len(note.Text), "lookup_bytes", len(note.Lookup), "truncated", note.Truncated, "read_ms", build.Sub(started).Milliseconds(), "build_us", time.Since(build).Microseconds())
		h.Report = func(method, outcome string) {
			log.Debug("handoff: progress", "method", method, "outcome", outcome, "elapsed_ms", time.Since(started).Milliseconds())
		}
	}
	if resume != "" {
		h.Rebuild = func() string {
			in.Resume = ""
			// The first pass validated all cuts, including the omitted ones.
			full, _ := chatswitch.BuildContext(in)
			h.Observe("session/replay", "rebuilt")
			return full.Text
		}
	}
	if note.Text == "" && note.Lookup == "" {
		return nil, nil
	}
	return h, nil
}

func lastVisit(visits []agent.Kind, kind agent.Kind) int {
	for i := len(visits) - 1; i >= 0; i-- {
		if visits[i] == kind {
			return i
		}
	}
	return -1
}

// No raw errors in forwarded diagnostics. Some providers include the prompt.
func dispatchOutcome(err error) string {
	switch {
	case err == nil:
		return "ok"
	case errors.Is(err, chatswitch.ErrBusy):
		return "busy"
	case errors.Is(err, chatswitch.ErrStale):
		return "stale"
	case errors.Is(err, store.ErrBoundary):
		return "history_changed"
	default:
		return "failed"
	}
}
