package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/SnapdragonPartners/maestro-llms/llms"
	"github.com/SnapdragonPartners/maestro-llms/llms/middleware"
	"github.com/SnapdragonPartners/maestro-llms/llms/ratelimit"
)

// Budget names, as Reason.Budget carries them (RUN-3, BUD-1).
const (
	BudgetTokens     = "tokens"
	BudgetTurns      = "turns"
	BudgetActiveTime = "active_time"
	BudgetDeadline   = "deadline"
	BudgetCost       = "cost"
)

// Budgets are a run's totals (BUD-1, ADR 0009). The host passes them with
// the run's first activation; they are recorded with the run's start and
// fixed for the run, so a later activation ignores ActivationInput.Budgets.
// In the host's ActivationInput.Budgets, a zero token, turn or active-time
// budget takes the agent type's default (ADR 0011, item 7); a field zero
// after that, and a zero deadline or cost, sets no limit.
type Budgets struct {
	// Deadline bounds elapsed calendar time across activations and waits
	// (BUD-2). It is enforced by the activation's context deadline, and an
	// activation that starts after it fails the run before doing any work.
	Deadline time.Time `json:"deadline,omitzero"`
	// Tokens bounds the tokens the run's model attempts consume.
	Tokens TokenBudget `json:"tokens,omitzero"`
	// Turns bounds the model turns the run is admitted: each logical call
	// to the model client counts once it is admitted, whether it then
	// succeeds, fails or is interrupted.
	Turns int `json:"turns,omitempty"`
	// ActiveTime bounds the time workers spend executing the run (BUD-2),
	// enforced by the activation's context.
	ActiveTime time.Duration `json:"active_time,omitempty"`
	// Cost bounds the run's cost in the unit of the host's Pricing
	// (BUD-4). Cost budgets are not built yet (MVP.md, BUD-1): a run that
	// sets one fails at its start with ReasonBudgetUnenforceable.
	Cost int64 `json:"cost,omitempty"`
}

// Pricing is the host's pricing function (BUD-4): the library does not
// price. Price returns the cost of usage on model in the host's unit, and
// false when the model is unpriced, which is an explicit unknown, never
// zero. It is a contract: cost budgets, which will call it, are not built
// yet (MVP.md, BUD-1).
type Pricing interface {
	Price(model ModelRef, usage Usage) (cost int64, ok bool)
}

// TokenBudget is a token budget and its kind (BUD-1). A hard budget (the
// default) is admitted only on a known-safe upper bound of each attempt's
// usage, from the model client's estimator; a request with none (an image
// or a document, say) fails the run with ReasonBudgetUnenforceable before
// it is sent (BUD-3, ADR 0014). An estimated
// budget is admitted on maestro-llms' estimate and may overshoot by one
// attempt's error.
type TokenBudget struct {
	Limit     int64 `json:"limit,omitempty"`
	Estimated bool  `json:"estimated,omitempty"`
}

// withDefaults returns b with each token, turn and active-time budget it
// leaves zero taken from d (ADR 0011, item 7). A token budget is taken
// whole, with its kind.
func (b Budgets) withDefaults(d *Budgets) Budgets { //nolint:gocritic // hugeParam: a value in, a value out
	if b.Tokens.Limit == 0 && !b.Tokens.Estimated {
		b.Tokens = d.Tokens
	}
	if b.Turns == 0 {
		b.Turns = d.Turns
	}
	if b.ActiveTime == 0 {
		b.ActiveTime = d.ActiveTime
	}
	return b
}

func (b *Budgets) validate() error {
	ps := b.Problems()
	errs := make([]error, 0, len(ps))
	for _, p := range ps {
		errs = append(errs, errors.New(p.Detail))
	}
	return errors.Join(errs...) //nolint:wrapcheck // the caller adds its context
}

// Problems lists each budget that is invalid, as a StartProblem naming it
// (ADR 0011, item 8; ADR 0024, item 5): a negative budget, or an
// estimated token budget with no limit. They are the budget problems
// Registry.CheckStart reports, which no agent type's defaults change (a
// default fills only a zero budget, and an estimated one takes none), so
// a host can check budgets before it knows the agent type.
func (b *Budgets) Problems() []StartProblem {
	var ps []StartProblem
	add := func(budget, format string, args ...any) {
		ps = append(ps, StartProblem{Check: CheckBudgets, Reason: ReasonConfigError, Budget: budget, Detail: fmt.Sprintf(format, args...)})
	}
	if b.Tokens.Limit < 0 {
		add(BudgetTokens, "token budget %d is negative", b.Tokens.Limit)
	}
	if b.Tokens.Estimated && b.Tokens.Limit == 0 {
		add(BudgetTokens, "token budget is estimated but sets no limit")
	}
	if b.Turns < 0 {
		add(BudgetTurns, "turn budget %d is negative", b.Turns)
	}
	if b.ActiveTime < 0 {
		add(BudgetActiveTime, "active-time budget %s is negative", b.ActiveTime)
	}
	if b.Cost < 0 {
		add(BudgetCost, "cost budget %d is negative", b.Cost)
	}
	return ps
}

// Consumption is what a run has consumed of its budgets (BUD-1, BUD-4),
// carried across activations in its checkpoints and rebuilt from the
// execution record's tail on recovery (ADR 0009).
type Consumption struct {
	// Models is the consumption per model route (BUD-4), ordered by
	// provider and name.
	Models []ModelConsumption `json:"models,omitempty"`
	// Tokens is the tokens charged: each attempt's observed usage, or its
	// reservation where usage is unknown.
	Tokens int64 `json:"tokens,omitempty"`
	// Turns is the model turns admitted.
	Turns int `json:"turns,omitempty"`
	// ActiveTime is the active time spent, as of the last record of it.
	ActiveTime time.Duration `json:"active_time,omitempty"`
	// TokensEstimated reports that Tokens includes an estimate: an attempt
	// whose usage is unknown, charged a reservation that is not a bound.
	TokensEstimated bool `json:"tokens_estimated,omitempty"`
}

// ModelConsumption is one model route's share of a run's consumption.
// InputTokens and OutputTokens are observed usage (output includes
// reasoning); Unknown counts attempts whose usage is unknown, charged
// their reservation.
type ModelConsumption struct {
	Model        ModelRef `json:"model"`
	Tokens       int64    `json:"tokens,omitempty"`
	InputTokens  int64    `json:"input_tokens,omitempty"`
	OutputTokens int64    `json:"output_tokens,omitempty"`
	Turns        int      `json:"turns,omitempty"`
	Unknown      int      `json:"unknown,omitempty"`
}

// Reservation is what a model attempt was admitted on (BUD-3), recorded in
// its model_attempt entry: Tokens, the input's size plus the output cap,
// and MaxTokens, the output cap sent (zero: none). Bound reports that the
// input's size is a known-safe upper bound rather than an estimate: a hard
// token budget's attempts are reserved on their bound (ADR 0014).
type Reservation struct {
	Tokens    int64 `json:"tokens"`
	MaxTokens int   `json:"max_tokens,omitempty"`
	Bound     bool  `json:"bound,omitempty"`
}

func (c *Consumption) clone() Consumption {
	out := *c
	out.Models = slices.Clone(c.Models)
	return out
}

func (c *Consumption) model(m ModelRef) *ModelConsumption {
	i, ok := slices.BinarySearchFunc(c.Models, m, func(e ModelConsumption, m ModelRef) int {
		return cmp.Or(cmp.Compare(e.Model.Provider, m.Provider), cmp.Compare(e.Model.Name, m.Name))
	})
	if !ok {
		c.Models = slices.Insert(c.Models, i, ModelConsumption{Model: m})
	}
	return &c.Models[i]
}

// admitTurn counts an admitted turn.
func (c *Consumption) admitTurn(m ModelRef) {
	c.Turns++
	c.model(m).Turns++
}

// charge charges an attempt: its observed usage, or, when u is nil or
// reports nothing, its reservation (BUD-3, BUD-4).
func (c *Consumption) charge(m ModelRef, u *Usage, res *Reservation) {
	mc := c.model(m)
	if n := usageTokens(u); n > 0 {
		c.Tokens = addSat(c.Tokens, n)
		mc.Tokens = addSat(mc.Tokens, n)
		mc.InputTokens = addSat(mc.InputTokens, int64(u.InputTokens))
		mc.OutputTokens = addSat(mc.OutputTokens, int64(outputTokens(u)))
		return
	}
	mc.Unknown++
	if res == nil {
		// An attempt recorded before budgets were built has no
		// reservation: its consumption is unknown and uncharged.
		c.TokensEstimated = true
		return
	}
	c.Tokens = addSat(c.Tokens, res.Tokens)
	mc.Tokens = addSat(mc.Tokens, res.Tokens)
	if !res.Bound {
		c.TokensEstimated = true
	}
}

// outputTokens is billable output, reasoning included (maestro-llms
// ADR-0016).
func outputTokens(u *Usage) int {
	return max(u.BillableOutputTokens, u.OutputTokens+u.ReasoningTokens)
}

// usageTokens is the tokens an observed usage is charged: all input plus
// billable output, or the provider's total where that is larger (Gemini's
// includes tool-use prompt tokens its input does not, maestro-llms
// ADR-0034). Zero means the usage is unknown.
func usageTokens(u *Usage) int64 {
	if u == nil {
		return 0
	}
	return max(int64(u.TotalTokens), int64(u.InputTokens)+int64(outputTokens(u)))
}

func addSat(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + b
}

// budgetRefusal is an attempt the budgets refuse: the run fails with code,
// naming budget.
type budgetRefusal struct {
	// err is the estimator's error behind a refusal, logged as a model
	// error (ADR 0033); detail holds only its summary.
	err                  error
	code, budget, detail string
}

// admitTurn admits a logical model call against the run's budgets (BUD-1,
// BUD-3, ADR 0014): it checks the turn budget and, with a token budget,
// lowers req.MaxTokens to what the budget leaves after the request's input:
// its known-safe bound for a hard budget, its estimate for an estimated
// one. It neither counts the turn nor reserves anything: each attempt is
// admitted by admitAttempt, and the first attempt's commit counts the turn
// (ADR 0009, items 4 and 7).
func (a *activation) admitTurn(req *llms.ChatRequest, c *ModelClient) *budgetRefusal {
	b := &a.budgets
	if b.Turns > 0 && a.used.Turns >= b.Turns {
		return &budgetRefusal{code: ReasonBudgetExhausted, budget: BudgetTurns, detail: fmt.Sprintf("turn budget %d exhausted", b.Turns)}
	}
	if b.Tokens.Limit == 0 {
		return nil
	}
	var input int64
	if b.Tokens.Estimated {
		input = int64(c.est.EstimateChat(*req).InputTokens)
	} else {
		// The input's bound does not depend on the output cap, but no
		// bound is given for a request without one.
		probe := *req
		if probe.MaxTokens <= 0 {
			probe.MaxTokens = 1
		}
		u, refusal := a.bound(&probe, c)
		if refusal != nil {
			return refusal
		}
		input = int64(u.InputTokens)
	}
	left := b.Tokens.Limit - a.used.Tokens
	// A thinking budget must stay below the output cap (Anthropic's
	// budget_tokens), so the cap the budget leaves must exceed it: lowering
	// the cap never makes a valid request invalid. A prompt whose own cap
	// is below its thinking budget is invalid without any budget, and is
	// not refused here (ADR 0009, item 5).
	var thinking int64
	if req.Reasoning != nil && req.Reasoning.BudgetTokens > 0 {
		thinking = int64(req.Reasoning.BudgetTokens)
	}
	if input+thinking >= left {
		kind := "bounded"
		if b.Tokens.Estimated {
			kind = "estimated"
		}
		return &budgetRefusal{code: ReasonBudgetExhausted, budget: BudgetTokens, detail: fmt.Sprintf(
			"token budget %d: %d consumed, and the next request's input is %s at %d with a thinking budget of %d",
			b.Tokens.Limit, a.used.Tokens, kind, input, thinking)}
	}
	if out := left - input; req.MaxTokens <= 0 || int64(req.MaxTokens) > out {
		req.MaxTokens = int(min(out, math.MaxInt32))
	}
	return nil
}

// admitAttempt admits one provider attempt of the call admitTurn admitted,
// against what the token budget leaves now (a retried attempt was charged
// its reservation), and returns its reservation (BUD-3, ADR 0014): a hard
// budget reserves the request's known-safe bound, input plus output cap,
// and refuses the attempt when it does not fit; an estimated budget
// reserves the estimate and refuses an attempt whose estimated input leaves
// no output token, or a retry whose whole estimate no longer fits (its cap
// was lowered before the failed attempt was charged), so a run overshoots
// an estimated budget by no more than one attempt's estimation error; with
// no token budget the estimate is still reserved, so an attempt whose usage
// is unknown is charged something.
func (a *activation) admitAttempt(req *llms.ChatRequest, c *ModelClient, retry bool) (Reservation, *budgetRefusal) {
	b := &a.budgets
	left := b.Tokens.Limit - a.used.Tokens
	if b.Tokens.Limit > 0 && !b.Tokens.Estimated {
		u, refusal := a.bound(req, c)
		if refusal != nil {
			return Reservation{}, refusal
		}
		tokens := int64(u.Tokens())
		if tokens > left {
			return Reservation{}, &budgetRefusal{code: ReasonBudgetExhausted, budget: BudgetTokens, detail: fmt.Sprintf(
				"token budget %d: %d consumed, and the next attempt's bound is %d", b.Tokens.Limit, a.used.Tokens, tokens)}
		}
		return Reservation{Tokens: tokens, MaxTokens: req.MaxTokens, Bound: true}, nil
	}
	est := c.est.EstimateChat(*req)
	if b.Tokens.Limit > 0 && int64(est.InputTokens) >= left {
		return Reservation{}, &budgetRefusal{code: ReasonBudgetExhausted, budget: BudgetTokens, detail: fmt.Sprintf(
			"token budget %d: %d consumed, and the next attempt's input is estimated at %d", b.Tokens.Limit, a.used.Tokens, est.InputTokens)}
	}
	if b.Tokens.Limit > 0 && retry && int64(est.Tokens()) > left {
		return Reservation{}, &budgetRefusal{code: ReasonBudgetExhausted, budget: BudgetTokens, detail: fmt.Sprintf(
			"token budget %d: %d consumed, and the retry is estimated at %d", b.Tokens.Limit, a.used.Tokens, est.Tokens())}
	}
	return Reservation{Tokens: int64(est.Tokens()), MaxTokens: req.MaxTokens}, nil
}

// bound is req's known-safe usage bound from the client's estimator
// (maestro-llms' middleware.InputBounder, ADR 0014 item 6), or the refusal
// of a hard token budget that has none.
func (a *activation) bound(req *llms.ChatRequest, c *ModelClient) (ratelimit.UsageUnits, *budgetRefusal) {
	bounder, ok := c.est.(middleware.InputBounder)
	if !ok {
		return ratelimit.UsageUnits{}, &budgetRefusal{code: ReasonBudgetUnenforceable, budget: BudgetTokens, detail: "hard token budget: the model client's estimator gives no input bound (middleware.InputBounder); configure the budget as estimated"}
	}
	u, ok, err := bounder.BoundChat(c.Model(), *req)
	if err != nil {
		return ratelimit.UsageUnits{}, &budgetRefusal{err: err, code: ReasonModelError, detail: modelErrorSummary(&runtimeError{err: err, prefix: "bound the request"})}
	}
	if !ok {
		return ratelimit.UsageUnits{}, &budgetRefusal{code: ReasonBudgetUnenforceable, budget: BudgetTokens, detail: "hard token budget: no known-safe input bound for this request (an image or document, tools on a provider that does not document their overhead, a provider with no bound, or provider parameters); configure the budget as estimated"}
	}
	return u, nil
}

// clocks derives the activation's context from the run's time budgets
// (BUD-2): the deadline as a context deadline, active time as a timeout of
// what is left. Either ends the context with a *BudgetExhausted cause, which
// fails the run naming the budget. An activation that starts with either
// spent ends at once, before doing any work.
func (a *activation) clocks(ctx context.Context) (context.Context, context.CancelFunc) {
	a.clockStart = time.Now()
	a.activeBase = a.used.ActiveTime
	cancels := []context.CancelFunc{}
	if !a.budgets.Deadline.IsZero() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadlineCause(ctx, a.budgets.Deadline, &BudgetExhausted{Budget: BudgetDeadline})
		cancels = append(cancels, cancel)
	}
	if a.budgets.ActiveTime > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, a.budgets.ActiveTime-a.activeBase, &BudgetExhausted{Budget: BudgetActiveTime})
		cancels = append(cancels, cancel)
	}
	return ctx, func() {
		for _, c := range cancels {
			c()
		}
	}
}

// consumed returns the run's consumption now: active time includes this
// activation's so far.
func (a *activation) consumed() Consumption {
	c := a.used.clone()
	c.ActiveTime = a.activeTime()
	return c
}

// activeTime is the run's active time now.
func (a *activation) activeTime() time.Duration {
	if a.clockStart.IsZero() {
		return a.used.ActiveTime
	}
	return a.activeBase + time.Since(a.clockStart)
}
