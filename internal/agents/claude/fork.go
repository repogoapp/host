package claude

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/session"
)

// Fork copies the session's transcript under a new id, which the CLI resumes
// as it does its own forks. Its --fork-session saves nothing until a message
// is sent, so it can't make a fork on its own.
func (p *Provider) Fork(_ context.Context, req agent.ForkRequest) (string, error) {
	found, err := filepath.Glob(filepath.Join(p.home, "projects", "*", req.SessionID+".jsonl"))
	if err != nil {
		return "", err
	}
	if len(found) == 0 {
		return "", session.ErrNotFound
	}
	from, id := found[0], uuid.NewString()
	last := -1
	if req.AfterTurn != "" {
		if last, err = p.sessions.lastLine(from, req.AfterTurn); err != nil {
			return "", err
		}
	}
	to := filepath.Join(filepath.Dir(from), id+".jsonl")

	// Its subagents' transcripts first, so the copy never lists without them.
	// One a cut leaves out of the chat has no call that names it.
	children := filepath.Join(strings.TrimSuffix(to, ".jsonl"), "subagents")
	err = os.CopyFS(children, os.DirFS(filepath.Join(strings.TrimSuffix(from, ".jsonl"), "subagents")))
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err == nil {
		was, is := []byte(`"sessionId":"`+req.SessionID+`"`), []byte(`"sessionId":"`+id+`"`)
		n := 0
		err = session.CopyLines(from, to, func(line []byte) []byte {
			if n++; last >= 0 && n > last {
				return nil
			}
			return bytes.ReplaceAll(line, was, is)
		})
	}
	if err != nil {
		_ = os.RemoveAll(filepath.Dir(children))
		return "", err
	}
	return id, nil
}

// lastLine is the number of the last line in the transcript at path that turn
// has a row on, counting from one. Rows get their turns as Normalize gives them.
func (c *Sessions) lastLine(path, turn string) (int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var events []agent.Event
	r := bufio.NewReaderSize(f, 64<<10)
	for n := 1; ; n++ {
		line, err := r.ReadBytes('\n')
		if err == io.EOF {
			break
		}
		if err != nil {
			return 0, err
		}
		for _, e := range session.Parse(c, line) {
			// Normalize drops late results, so each event carries its line.
			e.Seq = uint64(n)
			events = append(events, e)
		}
	}
	last := 0
	for _, e := range c.Normalize(events) {
		if e.TurnID == turn {
			last = int(e.Seq)
		}
	}
	if last == 0 {
		return 0, session.ErrNotFound
	}
	return last, nil
}
