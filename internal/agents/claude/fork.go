package claude

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/session"
)

// Fork copies the session's transcript under a new id, which the CLI resumes
// as it does its own forks. Its --fork-session saves nothing until a message
// is sent, so it can't make a fork on its own. The CLI tells Claude about a
// folder that isn't the one its last turn ran in.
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
	dir := filepath.Dir(from)
	move := func(line []byte) []byte { return line }
	if req.Moved {
		name := encodeProjectPart(req.Cwd)
		if len(name) > maxProjectDir {
			return "", fmt.Errorf("%w: the folder's path is too long to move a Claude chat to", errkind.ErrUnavailable)
		}
		dir = filepath.Join(p.home, "projects", name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		if move, err = moveTo(req.Cwd); err != nil {
			return "", err
		}
	}
	to := filepath.Join(dir, id+".jsonl")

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
			return move(bytes.ReplaceAll(line, was, is))
		})
	}
	if err != nil {
		_ = os.RemoveAll(filepath.Dir(children))
		return "", err
	}
	return id, nil
}

// maxProjectDir is the longest project directory name Claude spells out whole;
// it cuts a longer one and adds a hash.
const maxProjectDir = 200

// moveTo edits a transcript's lines to start in cwd. Only the first folder
// changes: it is where the session is listed, and the rest say where turns ran.
func moveTo(cwd string) (func(line []byte) []byte, error) {
	to, err := json.Marshal(cwd)
	if err != nil {
		return nil, err
	}
	moved := false
	return func(line []byte) []byte {
		var at struct {
			Cwd json.RawMessage `json:"cwd"`
		}
		if moved || json.Unmarshal(line, &at) != nil || len(at.Cwd) == 0 {
			return line
		}
		moved = true
		return bytes.Replace(line, []byte(`"cwd":`+string(at.Cwd)), []byte(`"cwd":`+string(to)), 1)
	}, nil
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
