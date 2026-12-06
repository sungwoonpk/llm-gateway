package router

import (
	"math"
	"sync"
)

// The allowance is kept in thousandths of a retry. Adding 0.1 ten times in floating point gives 0.9999999999999999,
// and a budget that is a hair short of a retry after exactly ten requests would be a bug nobody could see.
const unit = 1000

// BudgetConfig tunes a Budget.
type BudgetConfig struct {
	// Ratio is how much retrying a request earns: 0.1 allows about one retry for every ten requests, over time.
	Ratio float64
	// Max caps the savings, so a long quiet period does not buy a burst of retries later.
	Max float64
}

// Budget limits retries against one provider to a fraction of the traffic it receives. Without a limit, a provider that
// starts failing gets every request twice, and the extra load that was meant to mask the failure deepens it. With a
// budget, retries stay cheap while failures are rare and stop once they are common, and the circuit breaker and the
// next provider in the chain take over.
type Budget struct {
	earn, max int64 // in thousandths of a retry
	mu        sync.Mutex
	tokens    int64
}

// NewBudget starts with a full allowance, so the first failures of a fresh process can still be retried.
func NewBudget(cfg BudgetConfig) *Budget {
	max := int64(math.Round(cfg.Max * unit))
	return &Budget{earn: int64(math.Round(cfg.Ratio * unit)), max: max, tokens: max}
}

// Deposit records one request to the provider.
func (b *Budget) Deposit() {
	b.mu.Lock()
	b.tokens += b.earn
	if b.tokens > b.max {
		b.tokens = b.max
	}
	b.mu.Unlock()
}

// TryRetry spends one retry if there is one to spend.
func (b *Budget) TryRetry() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.tokens < unit {
		return false
	}
	b.tokens -= unit
	return true
}

// Tokens is the current allowance, for inspection.
func (b *Budget) Tokens() float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return float64(b.tokens) / unit
}
