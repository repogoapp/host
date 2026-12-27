package grok

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/repogoapp/host/internal/agent"
	"github.com/repogoapp/host/internal/agentusage"
)

// Grok's limits are what its agent answers to x.ai/billing: the account's
// share of its plan's credits spent this period (a week or a month), asked
// of xAI with grok's own sign-in. It starts no session and spends nothing.

// billingMethod is grok's own ACP method for it; ACP sends an agent's own
// methods with a leading underscore.
const billingMethod = "_x.ai/billing"

// usageTimeout bounds one reading; grok starts and asks xAI.
const usageTimeout = 45 * time.Second

// Usage is the account's credit window, or last when grok can't answer.
func (p *Provider) Usage(ctx context.Context, last agentusage.Usage) agentusage.Usage {
	if p.deps.Root != "" {
		// A test host never reads the user's own account.
		return agentusage.Usage{}
	}
	_, _, cli := signedIn(p.home)
	account := agentusage.AccountOf(cli)
	usage, err := p.readUsage(ctx)
	if err != nil {
		if p.deps.Log != nil {
			p.deps.Log.Info("grok limits unavailable", "err", err)
		}
		if len(last.Windows) > 0 {
			return last
		}
		return agentusage.Usage{Account: account}
	}
	usage.Account = account
	return usage
}

func (p *Provider) readUsage(ctx context.Context) (agentusage.Usage, error) {
	dir, err := p.catalogDir()
	if err != nil {
		return agentusage.Usage{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, usageTimeout)
	defer cancel()
	var raw json.RawMessage
	if err := p.run.Call(ctx, dir, billingMethod, map[string]any{}, &raw); err != nil {
		return agentusage.Usage{}, err
	}
	return billingUsage(raw, time.Now())
}

// billing is the parts of grok's answer the host shows. Amounts are USD
// cents as {val}, and a zero one comes as {}.
type billing struct {
	Config *struct {
		CreditUsagePercent *float64 `json:"creditUsagePercent"`
		CurrentPeriod      *struct {
			Type  string `json:"type"`
			Start string `json:"start"`
			End   string `json:"end"`
		} `json:"currentPeriod"`
		MonthlyLimit       *cents `json:"monthlyLimit"`
		Used               *cents `json:"used"`
		PrepaidBalance     *cents `json:"prepaidBalance"`
		BillingPeriodStart string `json:"billingPeriodStart"`
		BillingPeriodEnd   string `json:"billingPeriodEnd"`
	} `json:"config"`
	SubscriptionTier string `json:"subscription_tier"`
}

type cents struct {
	Val int64 `json:"val"`
}

// billingUsage reads the answer as one window: the period's credits spent,
// resetting when the period ends. An older server names a monthly budget
// and what was used of it instead of a percent. xAI leaves the percent out
// while it is zero, as it is right after a reset.
func billingUsage(raw []byte, now time.Time) (agentusage.Usage, error) {
	var b billing
	if err := json.Unmarshal(raw, &b); err != nil {
		return agentusage.Usage{}, err
	}
	c := b.Config
	if c == nil {
		return agentusage.Usage{}, errors.New("grok has no billing for this account")
	}
	used := -1.0
	switch {
	case c.CreditUsagePercent != nil:
		used = *c.CreditUsagePercent
	case c.MonthlyLimit != nil && c.MonthlyLimit.Val > 0 && c.Used != nil:
		used = 100 * float64(c.Used.Val) / float64(c.MonthlyLimit.Val)
	case c.MonthlyLimit == nil && c.CurrentPeriod != nil && c.CurrentPeriod.End != "":
		used = 0
	}
	if used < 0 {
		return agentusage.Usage{}, errors.New("grok's billing names no usage")
	}
	kind, start, end := "", c.BillingPeriodStart, c.BillingPeriodEnd
	if p := c.CurrentPeriod; p != nil {
		kind, start, end = p.Type, firstOf(p.Start, start), firstOf(p.End, end)
	}
	minutes, label := periodOf(kind, start, end)
	w := agentusage.Window{
		ID: "credits", Label: label, WindowMinutes: minutes, IsActive: true,
		UsedPercent: math.Round(math.Max(0, math.Min(100, used))*10) / 10,
	}
	if t, err := time.Parse(time.RFC3339, end); err == nil && t.After(now) {
		w.ResetsAt = t.Unix()
	}
	out := agentusage.Usage{
		Available: true, CapturedAtMS: now.UnixMilli(), Plan: b.SubscriptionTier,
		Windows: []agentusage.Window{w},
	}
	if c.PrepaidBalance != nil && c.PrepaidBalance.Val > 0 {
		out.Balance = &agentusage.Balance{Remaining: float64(c.PrepaidBalance.Val) / 100, Unit: "usd"}
	}
	return out, nil
}

// periodOf is a period's length and label: a week, else a month, else as
// long as its start and end say.
func periodOf(kind, start, end string) (int64, string) {
	kind = strings.ToUpper(kind)
	switch {
	case strings.Contains(kind, "WEEK"):
		return 10080, "Weekly"
	case strings.Contains(kind, "MONTH"):
		return 43200, "Monthly"
	}
	from, err1 := time.Parse(time.RFC3339, start)
	to, err2 := time.Parse(time.RFC3339, end)
	if err1 != nil || err2 != nil || !to.After(from) {
		return 43200, "Monthly"
	}
	minutes := int64(to.Sub(from) / time.Minute)
	return minutes, agentusage.WindowLabel(minutes, "Monthly")
}

// costTicks is how many of grok's costUsdTicks make a dollar.
const costTicks = 1e10

// promptUsage is a prompt's tokens and cost, from its result's _meta: usage
// adds up every model call it made, cached input included, and totalTokens
// is what the session's context holds after the last. The window is the
// model's, from the list grok's initialize answers with.
func promptUsage(agentMeta, result json.RawMessage) agent.Usage {
	var r struct {
		TotalTokens int64  `json:"totalTokens"`
		ModelID     string `json:"modelId"`
		Usage       struct {
			Input      int64   `json:"inputTokens"`
			Output     int64   `json:"outputTokens"`
			CacheRead  int64   `json:"cachedReadTokens"`
			CacheWrite int64   `json:"cacheCreationTokens"`
			CostTicks  float64 `json:"costUsdTicks"`
		} `json:"usage"`
	}
	if json.Unmarshal(result, &r) != nil {
		return agent.Usage{}
	}
	u := r.Usage
	return agent.Usage{
		InputTokens:  max(0, u.Input-u.CacheRead-u.CacheWrite),
		OutputTokens: u.Output, CacheReadTokens: u.CacheRead, CacheCreationTokens: u.CacheWrite,
		CostUSD:     u.CostTicks / costTicks,
		ContextUsed: r.TotalTokens, ContextSize: contextWindow(agentMeta, r.ModelID),
	}
}

// contextWindow is model's window in tokens, or 0 when grok doesn't say.
func contextWindow(agentMeta json.RawMessage, model string) int64 {
	var m struct {
		ModelState struct {
			AvailableModels []struct {
				ModelID string `json:"modelId"`
				Meta    struct {
					TotalContextTokens int64 `json:"totalContextTokens"`
				} `json:"_meta"`
			} `json:"availableModels"`
		} `json:"modelState"`
	}
	if json.Unmarshal(agentMeta, &m) != nil {
		return 0
	}
	for _, a := range m.ModelState.AvailableModels {
		if a.ModelID == model {
			return a.Meta.TotalContextTokens
		}
	}
	return 0
}
