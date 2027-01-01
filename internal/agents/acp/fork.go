package acp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/google/uuid"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/session"
)

// Fork has the agent copy the chat's session and starts a transcript for the
// copy with the turns so far. The new session stays open in the agent's
// process, with the servers and instructions a new chat's session gets.
func (p *Provider) Fork(ctx context.Context, req agent.ForkRequest) (string, error) {
	if req.AfterTurn != "" {
		return "", fmt.Errorf("%w: %s copies a chat only as it stands", errkind.ErrUnavailable, p.cfg.Name)
	}
	if req.Moved {
		return "", fmt.Errorf("%w: %s copies a chat only in its own folder", errkind.ErrUnavailable, p.cfg.Name)
	}
	turn := agent.TurnRequest{SessionID: req.SessionID, Cwd: req.Cwd, Device: req.Device}
	from, err := p.open(turn, agent.TurnIO{})
	if err != nil {
		return "", err
	}
	if from.session == "" {
		return "", fmt.Errorf("%w: %s hasn't started this chat yet", errkind.ErrInvalid, p.cfg.Name)
	}
	proc, err := p.acquire(ctx, from.launch, agent.TurnIO{})
	if err != nil {
		return "", err
	}
	defer p.pool.Release(proc.key, proc)
	if proc.caps.SessionCapabilities.Fork == nil {
		return "", fmt.Errorf("%w: this version of %s can't fork a chat", errkind.ErrUnavailable, p.cfg.Name)
	}

	id := uuid.NewString()
	to := chat{id: id, launch: from.launch, file: &transcript{path: p.sessions.path(id)}, kind: p.cfg.Kind}
	cs := &chatSession{key: to.key(), proc: proc, file: to.file}
	params := sessionParams{
		SessionID: from.session, Cwd: proc.workdir,
		MCPServers: p.servers(ctx, to, proc, turn)(cs), Meta: p.meta(turn),
	}
	open, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	var forked newSessionResult
	if err := proc.client.Call(open, methodFork, params, &forked); err != nil {
		cs.end()
		return "", failure{name: proc.name, step: "couldn't fork the chat", err: err}
	}
	cs.id = forked.SessionID
	if err := p.copyTranscript(from, to, cs.id); err != nil {
		cs.end()
		_ = os.Remove(to.file.path)
		return "", err
	}
	proc.register(to, cs)
	proc.setOptions(cs, forked.ConfigOptions)
	return id, nil
}

// copyTranscript starts to's file with from's turns and the forked session.
func (p *Provider) copyTranscript(from, to chat, forked string) error {
	if from.session != from.id || p.cfg.Past == nil {
		keep := func(line []byte) []byte { return line }
		if err := session.CopyLines(from.file.path, to.file.path, keep); err != nil {
			return err
		}
		return to.file.append(line{Type: lineSession, Session: forked})
	}
	// A chat the agent began on its own: its turns are in the agent's record.
	events, err := p.cfg.Past(from.session)
	if err != nil {
		return err
	}
	if len(events) == 0 {
		return errors.New("the chat has no messages to fork")
	}
	if _, err := createTranscript(to.file.path, from.launch.ID, from.launch.Project); err != nil {
		return err
	}
	if err := to.file.append(line{Type: lineSession, Session: forked}); err != nil {
		return err
	}
	for _, e := range events {
		at := time.UnixMilli(e.At).UTC().Format(time.RFC3339Nano)
		if err := to.file.append(line{Type: lineEvent, At: at, Event: &e}); err != nil {
			return err
		}
	}
	return nil
}
