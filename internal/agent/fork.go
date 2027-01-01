package agent

import (
	"context"
	"fmt"
	"time"

	"github.com/repogoapp/host/internal/device"
	"github.com/repogoapp/host/internal/errkind"
)

// Forker is an Adapter that copies a conversation into a new one with its own
// session id. The original is left alone, its running turn included, and
// nothing is sent to the new one.
type Forker interface {
	Fork(ctx context.Context, req ForkRequest) (sessionID string, err error)
}

// ForkRequest is the conversation to copy and the folder it runs in.
type ForkRequest struct {
	SessionID string
	Cwd       string
	// Moved is whether Cwd is another folder than the conversation ran in. An
	// agent that can't move a copy answers ErrUnavailable.
	Moved bool
	// Device asked for the fork: an agent that opens the copy at once gives
	// it that device's instructions, which its first message then matches.
	Device device.ID
	// AfterTurn is the last turn to copy, as the agent names it; empty copies
	// the conversation as it stands. An agent that can't answers ErrUnavailable.
	AfterTurn string
}

// forkTimeout covers an agent that has to start before it can fork.
const forkTimeout = 2 * time.Minute

// Fork copies one of kind's conversations and returns the copy's session id.
// An agent that can't is refused.
func (m *Manager) Fork(ctx context.Context, kind Kind, req ForkRequest) (string, error) {
	adapter := m.adapters[kind]
	forker, ok := adapter.(Forker)
	if !ok {
		return "", fmt.Errorf("%w: %s chats can't be forked", errkind.ErrUnavailable, kind)
	}
	if err := adapter.Available(); err != nil {
		return "", fmt.Errorf("%w: %w", errkind.ErrUnavailable, err)
	}
	ctx, cancel := context.WithTimeout(ctx, forkTimeout)
	defer cancel()
	return forker.Fork(ctx, req)
}
