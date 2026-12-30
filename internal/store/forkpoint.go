package store

import (
	"strconv"
	"strings"

	"github.com/repogoapp/host/internal/errkind"
)

// ForkPoint is how much of a chat a fork keeps.
type ForkPoint struct {
	// Visits is how many agents' visits stay, the last one maybe in part.
	Visits int
	// Range is the chat's range that last visit is in, or -1 when only a fork
	// file has it, so no session can be copied.
	Range int
	// Turn is the last turn kept, as its session names it, and Events how many
	// of that session's events lead up to its end. Empty for a whole chat.
	Turn   string
	Events int

	// rows is how many of the chat's rows stay and marks how many of its forks'
	// dividers are among them; -1 keeps them all, later ones too.
	rows, marks int
}

// Whole reports whether the fork keeps the chat as it stands.
func (p ForkPoint) Whole() bool { return p.rows < 0 }

func wholeChat(ranges []ChatSession) ForkPoint {
	p := ForkPoint{Visits: len(Visits(ranges)), Range: len(ranges) - 1, rows: -1, marks: -1}
	if ranges[p.Range].Placeholder() {
		p.Range = -1
	}
	return p
}

// ForkPoint finds where turn ends in id, an assigned chat. An empty turn, or
// the chat's last one, keeps the whole chat.
func (s *Store) ForkPoint(id ChatID, turn string) (p ForkPoint, err error) {
	err = s.inRead(func(r reader) error {
		ranges, err := chatSessions(r, id)
		if err != nil {
			return err
		}
		if p = wholeChat(ranges); turn == "" {
			return nil
		}
		stored, err := chatRows(r, ranges[0])
		if err != nil {
			return err
		}
		last := -1
		for i, m := range stored {
			if m.Turn == turn {
				last = i
			}
		}
		switch last {
		case -1:
			return errkind.ErrInvalid.Errorf("that reply is no longer in the chat")
		case len(stored) - 1:
			return nil
		}
		p, err = cutAfter(ranges, stored[:last+1], turn)
		return err
	})
	return p, err
}

// cutAfter is the point past kept, a chat's first rows, which turn ends.
func cutAfter(ranges []ChatSession, kept []Message, turn string) (ForkPoint, error) {
	p := ForkPoint{rows: len(kept)}
	visit, events := 0, 0
	for _, m := range kept {
		event, err := m.chatEvent()
		if err != nil {
			return p, err
		}
		switch event {
		case "":
			events++
		case ChatEventFork:
			p.marks++
		case ChatEventSwitch:
			visit, events = visit+1, 0
		}
	}
	p.Visits = visit + 1
	before := len(ranges[0].Before)
	p.Range = visit - before
	if p.Range >= len(ranges) {
		return p, ErrBoundary
	}
	if p.Range < 0 || ranges[p.Range].Placeholder() {
		p.Range = -1
		return p, nil
	}
	if p.Range > 0 {
		turn = strings.TrimPrefix(turn, strconv.Itoa(visit)+":")
	}
	p.Turn, p.Events = turn, ranges[p.Range].StartIndex+events
	return p, nil
}
