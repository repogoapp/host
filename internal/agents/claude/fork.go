package claude

import (
	"bytes"
	"context"
	"errors"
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
	to := filepath.Join(filepath.Dir(from), id+".jsonl")

	// Its subagents' transcripts first, so the copy never lists without them.
	children := filepath.Join(strings.TrimSuffix(to, ".jsonl"), "subagents")
	err = os.CopyFS(children, os.DirFS(filepath.Join(strings.TrimSuffix(from, ".jsonl"), "subagents")))
	if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if err == nil {
		was, is := []byte(`"sessionId":"`+req.SessionID+`"`), []byte(`"sessionId":"`+id+`"`)
		err = session.CopyLines(from, to, func(line []byte) []byte { return bytes.ReplaceAll(line, was, is) })
	}
	if err != nil {
		_ = os.RemoveAll(filepath.Dir(children))
		return "", err
	}
	return id, nil
}
