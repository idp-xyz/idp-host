package api

import (
	"context"
	"errors"
	"time"
)

// DefaultCreateBudget is what the outside calls of one run's creation may take together (D329). A caller waits longer than this plus the longest wait
// for the tenant's turn (postgres.Store.QuotaLockTimeout, 5 s): idp-workspace waits 30 s.
const DefaultCreateBudget = 20 * time.Second

// budgetReason is what a skipped or refused context says when the time was used up, whichever step used it.
const budgetReason = "the time the HOST gives the outside calls of a run's creation ran out"

type budgetKey struct{}

// withCreateBudget starts the budget of one creation: the time by which every outside call made for it has to be over. The context itself does not end
// then: what the creation reads and writes in the store goes on under the request's own context.
func (a *API) withCreateBudget(ctx context.Context) context.Context {
	budget := a.CreateBudget
	if budget <= 0 {
		budget = DefaultCreateBudget
	}
	return context.WithValue(ctx, budgetKey{}, time.Now().Add(budget))
}

// outside is the context of the outside calls of a creation: the request's, cut at the end of the budget when one was started.
func outside(ctx context.Context) (context.Context, context.CancelFunc) {
	if end, ok := ctx.Value(budgetKey{}).(time.Time); ok {
		return context.WithDeadline(ctx, end)
	}
	return context.WithCancel(ctx)
}

// budgetSpent says whether out, made by outside from ctx, is over because the budget is, and not because the caller went away.
func budgetSpent(ctx, out context.Context) bool {
	return ctx.Err() == nil && errors.Is(out.Err(), context.DeadlineExceeded)
}
