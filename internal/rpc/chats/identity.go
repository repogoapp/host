package chats

import (
	"context"

	"github.com/repogoapp/host/internal/rpc"
	"github.com/repogoapp/host/internal/store"
)

type handler[P, R any] func(context.Context, rpc.Caller, P) (R, error)

type chatTarget[P any] interface {
	*P
	target() *store.ChatID
}

// Normalize before authorization, retry hashing and joining a live room.
// The wire types stay intact, including an empty target for unsubscribe-all.
func byChat[P, R any, T chatTarget[P]](d Deps, handle handler[P, R]) handler[P, R] {
	return func(ctx context.Context, c rpc.Caller, p P) (R, error) {
		id := T(&p).target()
		if *id != "" {
			alias, err := d.Chats.ChatAlias(*id)
			if err != nil {
				var zero R
				return zero, err
			}
			*id = alias
		}
		return handle(ctx, c, p)
	}
}

// The caller is shared across requests. Resolve local parents on a copy,
// leaving another host's agent in its own namespace.
func (d Deps) localCaller(c rpc.Caller) (rpc.Caller, error) {
	if c.Agent == nil || c.Agent.HostID != "" {
		return c, nil
	}
	alias, err := d.Chats.CallerAlias(store.ChatID(c.Agent.ChatID))
	if err != nil {
		return c, err
	}
	if string(alias) != c.Agent.ChatID {
		local := *c.Agent
		local.ChatID = string(alias)
		c.Agent = &local
	}
	return c, nil
}

func (p *ListParams) target() *store.ChatID { return &p.Parent }
func (p *SendParams) target() *store.ChatID {
	if p.Target != nil && p.Target.ChatID != "" {
		return &p.Target.ChatID
	}
	return &p.ChatID
}
func (p *ChatParams) target() *store.ChatID             { return &p.ChatID }
func (p *AttachmentsParams) target() *store.ChatID      { return &p.ChatID }
func (p *MessagesParams) target() *store.ChatID         { return &p.ChatID }
func (p *SubagentParams) target() *store.ChatID         { return &p.ChatID }
func (p *WorkflowParams) target() *store.ChatID         { return &p.ChatID }
func (p *ToolsSubscribeParams) target() *store.ChatID   { return &p.ChatID }
func (p *ToolsUnsubscribeParams) target() *store.ChatID { return &p.ChatID }
func (p *ResolveParams) target() *store.ChatID          { return &p.ChatID }
func (p *PinParams) target() *store.ChatID              { return &p.ChatID }
func (p *UpdateParams) target() *store.ChatID           { return &p.ChatID }
func (p *SubscribeParams) target() *store.ChatID        { return &p.ChatID }
func (p *UnsubscribeParams) target() *store.ChatID      { return &p.ChatID }
func (p *ViewingParams) target() *store.ChatID          { return &p.ChatID }
