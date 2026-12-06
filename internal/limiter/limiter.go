// Package limiter holds the per-team rate limits (requests and tokens per minute) and dollar budgets.
//
// A request is admitted in one atomic step that checks all three limits and charges all three, or none: the cost is a
// reservation made from an estimate, because the real token count is only known when the answer is done. When the
// request ends, Settle replaces the estimate with the real count.
//
// The state lives in a Store. The memory store serves one process. The Redis store is shared by every gateway
// instance, so a team's limit holds however many instances there are.
package limiter

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Period is how long a budget lasts before it starts again from zero.
type Period string

const (
	Day   Period = "day"
	Month Period = "month"
)

// Limits is what one team may use. A zero field means no limit of that kind.
type Limits struct {
	RequestsPerMinute int64
	TokensPerMinute   int64
	// BudgetMicros is the budget for one period in millionths of a dollar. Whole numbers keep the sums exact.
	BudgetMicros int64
	Period       Period
}

// Unlimited reports whether nothing is limited, so that the request can skip the limiter altogether.
func (l Limits) Unlimited() bool {
	return l.RequestsPerMinute == 0 && l.TokensPerMinute == 0 && l.BudgetMicros == 0
}

// Reason says which limit refused a request.
type Reason string

const (
	ReasonRequests Reason = "requests"
	ReasonTokens   Reason = "tokens"
	ReasonBudget   Reason = "budget"
)

// Admission is a request for permission to run, with the estimates to reserve.
type Admission struct {
	Team   string
	Limits Limits
	// Tokens is the estimate of prompt plus answer. It is reserved from the token bucket.
	Tokens int64
	// Cost is the worst case in millionths of a dollar. It is reserved from the budget.
	Cost int64
	// PeriodKey names the budget period this admission falls in, and PeriodEnd is when that period is over.
	PeriodKey string
	PeriodEnd time.Time
}

// Decision is the answer to an Admission. The remaining counts are -1 for a limit that is not set.
type Decision struct {
	Allowed bool
	Reason  Reason
	// RetryAfter is how long until the refused limit would let this request through. Zero for a budget, which does
	// not refill until the period ends.
	RetryAfter        time.Duration
	RemainingRequests int64
	RemainingTokens   int64
	BudgetRemaining   int64
	BudgetResets      time.Time
}

// Settlement replaces the reserved estimates with what the request really used.
type Settlement struct {
	Team           string
	Limits         Limits
	PeriodKey      string
	PeriodEnd      time.Time
	ReservedTokens int64
	ActualTokens   int64
	ReservedCost   int64
	ActualCost     int64
	// Release also gives back the request itself, which an ordinary settlement keeps charged. It is for an admission
	// that was undone before the request ran at all.
	Release bool
}

// Store keeps the counters. Both operations are atomic with respect to every other caller of the same store.
type Store interface {
	Admit(ctx context.Context, a Admission) (Decision, error)
	Settle(ctx context.Context, s Settlement) error
}

// Policy is what to do with a request when the shared store cannot be reached.
type Policy string

const (
	// PolicyLocal keeps limiting with a counter in this process. Each instance then limits on its own, so the team's
	// real ceiling is up to the number of instances times the limit, until the store is back.
	PolicyLocal Policy = "local"
	// PolicyAllow lets every request through unchecked: availability over everything.
	PolicyAllow Policy = "allow"
	// PolicyDeny refuses every request: no way to overspend, at the price of an outage while the store is down.
	PolicyDeny Policy = "deny"
)

// ErrUnavailable is returned by Admit when the store is down and the policy is PolicyDeny.
var ErrUnavailable = errors.New("the rate limit store is unavailable")

// Options configure a Limiter.
type Options struct {
	// Store is the primary store, normally Redis. A nil Store means a memory store only.
	Store  Store
	Policy Policy
	// Cooldown is how long to leave a failed store alone before trying it again. Without it every request would pay
	// the store's timeout while it is down.
	Cooldown time.Duration
	Now      func() time.Time
	Log      *slog.Logger
}

// Limiter admits requests against a store and applies the policy when the store fails.
type Limiter struct {
	primary  Store
	local    *Memory
	policy   Policy
	cooldown time.Duration
	now      func() time.Time
	log      *slog.Logger

	mu        sync.Mutex
	downUntil time.Time // zero while the primary is believed healthy
	degraded  bool
}

// New builds a Limiter.
func New(o Options) *Limiter {
	l := &Limiter{primary: o.Store, policy: o.Policy, cooldown: o.Cooldown, now: o.Now, log: o.Log}
	if l.now == nil {
		l.now = time.Now
	}
	if l.log == nil {
		l.log = slog.New(slog.DiscardHandler)
	}
	if l.policy == "" {
		l.policy = PolicyLocal
	}
	if l.cooldown <= 0 {
		l.cooldown = 2 * time.Second
	}
	l.local = NewMemory(WithMemoryClock(l.now))
	if l.primary == nil {
		l.primary = l.local
	}
	return l
}

// Degraded reports whether the shared store is currently being skipped.
func (l *Limiter) Degraded() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.degraded
}

// Ticket is the reservation of an admitted request. Settle it exactly once when the request is over.
type Ticket struct {
	l     *Limiter
	store Store // nil when the request was let through unchecked
	s     Settlement
	once  sync.Once
}

// Admit asks for permission. A refusal is a Decision with Allowed false and a nil error. The Ticket is nil for a
// refusal, and for a request that is let through unchecked because the store is down under PolicyAllow it is a ticket
// that settles nothing.
func (l *Limiter) Admit(ctx context.Context, team string, lim Limits, tokens, cost int64) (*Ticket, Decision, error) {
	now := l.now()
	key, end := PeriodBounds(lim.Period, now)
	a := Admission{Team: team, Limits: lim, Tokens: tokens, Cost: cost, PeriodKey: key, PeriodEnd: end}

	store, err := l.pick()
	var d Decision
	if err == nil {
		d, err = store.Admit(ctx, a)
		if err != nil && store != Store(l.local) {
			l.markDown(err)
		} else if err == nil && store != Store(l.local) {
			l.markUp()
		}
	}
	if err != nil {
		// The store failed, or is being left alone.
		switch l.policy {
		case PolicyDeny:
			return nil, Decision{}, ErrUnavailable
		case PolicyAllow:
			return &Ticket{l: l}, allowAll(lim, end), nil
		default:
			store = l.local
			d, err = l.local.Admit(ctx, a)
			if err != nil {
				return nil, Decision{}, err
			}
		}
	}
	if !d.Allowed {
		return nil, d, nil
	}
	return &Ticket{l: l, store: store, s: Settlement{
		Team: team, Limits: lim, PeriodKey: key, PeriodEnd: end,
		ReservedTokens: tokens, ReservedCost: cost,
	}}, d, nil
}

// pick chooses the store for the next request: the primary, unless it is being left alone after a failure. Only one
// request per cooldown window gets to probe a store that is down.
func (l *Limiter) pick() (Store, error) {
	if l.primary == Store(l.local) {
		return l.local, nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if !l.downUntil.IsZero() && now.Before(l.downUntil) {
		return nil, ErrUnavailable
	}
	if !l.downUntil.IsZero() {
		l.downUntil = now.Add(l.cooldown) // this request is the probe; the rest keep waiting
	}
	return l.primary, nil
}

func (l *Limiter) markDown(err error) {
	l.mu.Lock()
	first := !l.degraded
	l.degraded = true
	l.downUntil = l.now().Add(l.cooldown)
	l.mu.Unlock()
	if first {
		l.log.Warn("rate limit store unavailable", "policy", string(l.policy), "error", err.Error())
	}
}

func (l *Limiter) markUp() {
	l.mu.Lock()
	was := l.degraded
	l.degraded = false
	l.downUntil = time.Time{}
	l.mu.Unlock()
	if was {
		l.log.Info("rate limit store is back")
	}
}

// Release undoes an admission whose request is not going to run, for instance because another limit refused it: the
// request, the reserved tokens and the reserved cost all go back, as if Admit had not been called. Like Settle it
// takes effect once, whichever of the two is called first.
func (t *Ticket) Release() {
	if t == nil || t.store == nil {
		return
	}
	t.once.Do(func() {
		t.s.Release = true
		t.send()
	})
}

// Settle replaces the estimate with the real usage. It does not depend on the request's context, which may already
// be cancelled because the client went away, and it gives up after a short while: a settlement that cannot be made
// leaves the estimate charged, which errs on the side of the limit.
func (t *Ticket) Settle(actualTokens, actualCost int64) {
	if t == nil || t.store == nil {
		return
	}
	t.once.Do(func() {
		t.s.ActualTokens, t.s.ActualCost = actualTokens, actualCost
		t.send()
	})
}

// send hands the settlement to the store. It must run inside t.once.
func (t *Ticket) send() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := t.store.Settle(ctx, t.s); err != nil {
		t.l.log.Warn("could not settle a reservation; the estimate stays charged", "team", t.s.Team, "error", err.Error())
	}
}

// PeriodBounds names the period that contains now and says when it ends. Periods are in UTC.
func PeriodBounds(p Period, now time.Time) (key string, end time.Time) {
	now = now.UTC()
	if p == Month {
		start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)
		return start.Format("200601"), start.AddDate(0, 1, 0)
	}
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	return start.Format("20060102"), start.AddDate(0, 0, 1)
}

func allowAll(l Limits, end time.Time) Decision {
	d := Decision{Allowed: true, RemainingRequests: -1, RemainingTokens: -1, BudgetRemaining: -1}
	if l.BudgetMicros > 0 {
		d.BudgetResets = end
	}
	return d
}
