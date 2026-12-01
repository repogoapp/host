// Package approvals is the `approvals.*` methods: the questions the host asks
// the user, and a paired phone's answer; the asking lives in internal/approvals.
package approvals

import (
	"context"

	core "github.com/repogoapp/host/internal/approvals"
	"github.com/repogoapp/host/internal/rpc"
)

type Deps struct {
	Approvals *core.Service
}

// ListResult is every open approval, oldest first.
type ListResult struct {
	Approvals []core.Approval `json:"approvals" wire:"array"`
}

// AnswerParams is a phone's answer: allow is the only yes.
type AnswerParams struct {
	ID    string `json:"id"`
	Allow bool   `json:"allow"`
}

// AnswerResult is how the approval ended, the first answer's when it was
// already decided.
type AnswerResult struct {
	Decision core.Decision `json:"decision"`
}

func Register(r *rpc.Router, d Deps) {
	rpc.Add(r, "approvals.list", d.list)
	// Only a paired phone answers, never the CLI, an agent or a plugin's ctx.host.
	rpc.Add(r, "approvals.answer", d.answer, rpc.Paired)
}

func (d Deps) list(context.Context, rpc.Caller, rpc.None) (ListResult, error) {
	return ListResult{Approvals: d.Approvals.List()}, nil
}

func (d Deps) answer(_ context.Context, c rpc.Caller, a AnswerParams) (AnswerResult, error) {
	decision, err := d.Approvals.Answer(a.ID, a.Allow)
	return AnswerResult{Decision: decision}, err
}
