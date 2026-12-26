// Package approvals is the `approvals.*` methods: the questions the host asks
// the user, a plugin's own question, and a paired phone's answer; the asking
// lives in internal/approvals.
package approvals

import (
	"context"
	"fmt"

	core "github.com/repogoapp/host/internal/approvals"
	"github.com/repogoapp/host/internal/errkind"
	"github.com/repogoapp/host/internal/rpc"
)

type Deps struct {
	Approvals *core.Service
}

func Register(r *rpc.Router, d Deps) {
	rpc.Add(r, "approvals.ask", d.ask, rpc.Plugins)
	rpc.Add(r, "approvals.list", d.list)
	// Only a paired phone answers, never the CLI, an agent or a plugin's ctx.host.
	rpc.Add(r, "approvals.answer", d.answer, rpc.Paired)
}

// ask puts a plugin's question on the phones under the plugin's own name and
// waits for the answer. A read never asks: a card showing one would ask on
// every refresh.
func (d Deps) ask(ctx context.Context, c rpc.Caller, a core.AskParams) (core.Answer, error) {
	if c.Plugin == "" {
		return core.Answer{}, fmt.Errorf("%w: approvals.ask is for plugins", errkind.ErrInvalid)
	}
	if c.PluginRead {
		return core.Answer{}, fmt.Errorf("%w: approvals.ask", rpc.ErrReadOnly)
	}
	return d.Approvals.AskPlugin(ctx, c.Plugin, string(c.PluginDevice), a)
}

func (d Deps) list(_ context.Context, c rpc.Caller, _ rpc.None) (core.ListResult, error) {
	return d.Approvals.List(string(c.Device)), nil
}

func (d Deps) answer(_ context.Context, c rpc.Caller, a core.AnswerParams) (core.AnswerResult, error) {
	return d.Approvals.Answer(string(c.Device), a)
}
