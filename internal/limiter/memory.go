package limiter

import (
	"context"
	"math"
	"sync"
	"time"
)

// bucket is a token bucket. Tokens refill continuously at limit per minute up to a capacity of one minute's worth,
// and can go negative after a settlement finds that an answer was longer than estimated, down to minus the capacity,
// so that a team that overran has to wait before its next request.
type bucket struct {
	tokens float64
	at     time.Time
}

type teamState struct {
	requests bucket
	hasReq   bool
	tokens   bucket
	hasTok   bool
	spent    map[string]int64 // micros spent, by period key
}

// Memory is a Store held in this process. It follows exactly the rules of the Redis store, which the shared tests in
// this package check by running the same cases against both.
type Memory struct {
	mu    sync.Mutex
	now   func() time.Time
	teams map[string]*teamState
	swept time.Time
}

// MemoryOption configures a Memory store.
type MemoryOption func(*Memory)

// WithMemoryClock replaces the clock, for tests.
func WithMemoryClock(now func() time.Time) MemoryOption { return func(m *Memory) { m.now = now } }

// NewMemory returns an empty store.
func NewMemory(opts ...MemoryOption) *Memory {
	m := &Memory{now: time.Now, teams: map[string]*teamState{}}
	for _, o := range opts {
		o(m)
	}
	return m
}

func (m *Memory) team(name string) *teamState {
	t, ok := m.teams[name]
	if !ok {
		t = &teamState{spent: map[string]int64{}}
		m.teams[name] = t
	}
	return t
}

// level is the content of a bucket at now, refilled but not yet stored.
func level(b bucket, has bool, limit int64, now time.Time) float64 {
	capacity := float64(limit)
	if !has {
		return capacity
	}
	elapsed := float64(now.Sub(b.at).Milliseconds())
	if elapsed < 0 {
		elapsed = 0
	}
	return math.Min(capacity, b.tokens+elapsed*capacity/60000)
}

// retryAfter is how long a bucket holding have needs to reach need.
func retryAfter(need, have float64, limit int64) time.Duration {
	ms := math.Ceil((need - have) * 60000 / float64(limit))
	return time.Duration(ms) * time.Millisecond
}

func (m *Memory) Admit(_ context.Context, a Admission) (Decision, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	t := m.team(a.Team)
	lim := a.Limits
	d := Decision{Allowed: true, RemainingRequests: -1, RemainingTokens: -1, BudgetRemaining: -1}

	var haveReq, haveTok float64
	// A request bigger than a whole bucket could never be admitted, so it is charged as one bucket's worth: it
	// runs when the bucket is full.
	needTok := math.Min(float64(a.Tokens), float64(lim.TokensPerMinute))
	if lim.RequestsPerMinute > 0 {
		haveReq = level(t.requests, t.hasReq, lim.RequestsPerMinute, now)
		if haveReq < 1 {
			return Decision{Reason: ReasonRequests, RetryAfter: retryAfter(1, haveReq, lim.RequestsPerMinute),
				RemainingRequests: int64(math.Floor(haveReq)), RemainingTokens: -1, BudgetRemaining: -1}, nil
		}
	}
	if lim.TokensPerMinute > 0 {
		haveTok = level(t.tokens, t.hasTok, lim.TokensPerMinute, now)
		if haveTok < needTok {
			return Decision{Reason: ReasonTokens, RetryAfter: retryAfter(needTok, haveTok, lim.TokensPerMinute),
				RemainingRequests: remaining(lim.RequestsPerMinute, haveReq), RemainingTokens: int64(math.Floor(haveTok)),
				BudgetRemaining: -1}, nil
		}
	}
	if lim.BudgetMicros > 0 {
		spent := t.spent[a.PeriodKey]
		if spent+a.Cost > lim.BudgetMicros {
			return Decision{Reason: ReasonBudget, RemainingRequests: remaining(lim.RequestsPerMinute, haveReq),
				RemainingTokens: remaining(lim.TokensPerMinute, haveTok), BudgetRemaining: max(0, lim.BudgetMicros-spent),
				BudgetResets: a.PeriodEnd}, nil
		}
	}

	if lim.RequestsPerMinute > 0 {
		t.requests, t.hasReq = bucket{tokens: haveReq - 1, at: now}, true
		d.RemainingRequests = int64(math.Floor(haveReq - 1))
	}
	if lim.TokensPerMinute > 0 {
		t.tokens, t.hasTok = bucket{tokens: haveTok - needTok, at: now}, true
		d.RemainingTokens = int64(math.Floor(haveTok - needTok))
	}
	if lim.BudgetMicros > 0 {
		t.spent[a.PeriodKey] += a.Cost
		d.BudgetRemaining = lim.BudgetMicros - t.spent[a.PeriodKey]
		d.BudgetResets = a.PeriodEnd
	}
	m.forget(now)
	return d, nil
}

// remaining turns a bucket level into the number reported to the client, or -1 when the limit is not set.
func remaining(limit int64, have float64) int64 {
	if limit == 0 {
		return -1
	}
	return int64(math.Floor(have))
}

func (m *Memory) Settle(_ context.Context, s Settlement) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	t := m.team(s.Team)
	lim := s.Limits
	if s.Release && lim.RequestsPerMinute > 0 {
		// A bucket that is already full stays full: level never reports more than a bucket holds.
		t.requests, t.hasReq = bucket{tokens: level(t.requests, t.hasReq, lim.RequestsPerMinute, now) + 1, at: now}, true
	}
	if lim.TokensPerMinute > 0 {
		// What was reserved was capped at one bucket, so what is given back is capped the same way.
		reserved := math.Min(float64(s.ReservedTokens), float64(lim.TokensPerMinute))
		have := level(t.tokens, t.hasTok, lim.TokensPerMinute, now) + reserved - float64(s.ActualTokens)
		capacity := float64(lim.TokensPerMinute)
		t.tokens, t.hasTok = bucket{tokens: math.Max(-capacity, math.Min(capacity, have)), at: now}, true
	}
	if lim.BudgetMicros > 0 {
		t.spent[s.PeriodKey] = max(0, t.spent[s.PeriodKey]+s.ActualCost-s.ReservedCost)
	}
	m.forget(now)
	return nil
}

// forget drops the state of buckets that would be full again, and old budget periods, so that a long-running process
// does not keep a record for every team and every day it has ever seen.
func (m *Memory) forget(now time.Time) {
	if now.Sub(m.swept) < time.Minute {
		return
	}
	m.swept = now
	for name, t := range m.teams {
		for k := range t.spent {
			// Period keys sort in time order, and only the newest of each length is ever used again, so the
			// previous ones can go once there is a newer one.
			for k2 := range t.spent {
				if len(k2) == len(k) && k2 > k {
					delete(t.spent, k)
					break
				}
			}
		}
		idle := now.Sub(t.requests.at) > 2*time.Minute && now.Sub(t.tokens.at) > 2*time.Minute
		if idle && len(t.spent) == 0 {
			delete(m.teams, name)
		}
	}
}
