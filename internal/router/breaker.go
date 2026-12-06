// Package router decides which provider answers a request: it walks the chain configured for a model, retries what is
// worth retrying, skips providers that are known to be down and gives up only when it has to.
package router

import (
	"sync"
	"time"
)

// State is the state of a circuit breaker.
type State int

const (
	// Closed is the normal state: requests go through, failures are counted.
	Closed State = iota
	// Open means the provider has failed too often in a row and is not called at all.
	Open
	// HalfOpen means the open period is over and one request at a time may test whether the provider is back.
	HalfOpen
)

func (s State) String() string {
	switch s {
	case Closed:
		return "closed"
	case Open:
		return "open"
	case HalfOpen:
		return "half-open"
	}
	return "unknown"
}

// BreakerConfig tunes a Breaker.
type BreakerConfig struct {
	// FailureThreshold is how many failures in a row open the breaker.
	FailureThreshold int
	// OpenFor is how long an open breaker refuses calls before it lets one through.
	OpenFor time.Duration
}

// Breaker stops calls to a provider that keeps failing, so that a dead provider costs one fast refusal instead of a
// timeout on every request, and gets room to recover instead of a stream of retries.
//
// Every call to Allow that returns true must be followed by exactly one of Success, Failure or Ignore. In the half-open
// state that is what releases the single test request.
type Breaker struct {
	cfg      BreakerConfig
	now      func() time.Time
	onChange func(from, to State)

	mu         sync.Mutex
	state      State
	failures   int
	openedAt   time.Time
	probing    bool
	probeStart time.Time
}

// NewBreaker builds a closed breaker. now and onChange may be nil.
func NewBreaker(cfg BreakerConfig, now func() time.Time, onChange func(from, to State)) *Breaker {
	if now == nil {
		now = time.Now
	}
	return &Breaker{cfg: cfg, now: now, onChange: onChange}
}

// transition changes the state and returns a function that tells the observer, to be called after the lock is released
// so that an observer can never deadlock the breaker.
func (b *Breaker) transition(to State) func() {
	from := b.state
	b.state = to
	if from == to || b.onChange == nil {
		return func() {}
	}
	return func() { b.onChange(from, to) }
}

// Allow reports whether a call may be made now.
func (b *Breaker) Allow() bool {
	b.mu.Lock()
	var notify func()
	allowed := false
	switch b.state {
	case Closed:
		allowed = true
	case Open:
		if b.now().Sub(b.openedAt) >= b.cfg.OpenFor {
			notify = b.transition(HalfOpen)
			b.probing, b.probeStart, allowed = true, b.now(), true
		}
	case HalfOpen:
		// One test request at a time. A test that never reported back, which would be a bug, must not shut the
		// provider out for ever, so a stale one is replaced after another open period.
		if !b.probing || b.now().Sub(b.probeStart) >= b.cfg.OpenFor {
			b.probing, b.probeStart, allowed = true, b.now(), true
		}
	}
	b.mu.Unlock()
	if notify != nil {
		notify()
	}
	return allowed
}

// Success records a call that showed the provider is working. It closes a half-open breaker.
func (b *Breaker) Success() {
	b.mu.Lock()
	var notify func()
	switch b.state {
	case Closed:
		b.failures = 0
	case HalfOpen:
		notify = b.transition(Closed)
		b.failures, b.probing = 0, false
	}
	b.mu.Unlock()
	if notify != nil {
		notify()
	}
}

// Started records a streamed answer whose first chunk has arrived: the provider responds, so a half-open breaker
// closes, but the answer is not yet known to be good, so a closed breaker keeps its count of failures. A provider that
// starts every stream and breaks it halfway is a failing provider, and resetting the count at the first chunk would
// hide that. A stream that ends cleanly calls Success.
func (b *Breaker) Started() {
	b.mu.Lock()
	var notify func()
	if b.state == HalfOpen {
		notify = b.transition(Closed)
		b.failures, b.probing = 0, false
	}
	b.mu.Unlock()
	if notify != nil {
		notify()
	}
}

// Failure records a call that showed the provider is not working. It opens the breaker after enough of them in a row,
// and reopens a half-open one at once: the provider is still down.
func (b *Breaker) Failure() {
	b.mu.Lock()
	var notify func()
	switch b.state {
	case Closed:
		b.failures++
		if b.failures >= b.cfg.FailureThreshold {
			notify = b.transition(Open)
			b.openedAt = b.now()
		}
	case HalfOpen:
		notify = b.transition(Open)
		b.openedAt, b.probing = b.now(), false
	}
	b.mu.Unlock()
	if notify != nil {
		notify()
	}
}

// Ignore ends a call that says nothing about the provider's health, such as one the client abandoned. It only releases
// the test slot of a half-open breaker.
func (b *Breaker) Ignore() {
	b.mu.Lock()
	if b.state == HalfOpen {
		b.probing = false
	}
	b.mu.Unlock()
}

// State returns the current state. An open breaker whose period is over still reports Open until the next Allow.
func (b *Breaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.state
}

// RetryAfter is how long until an open breaker lets a test request through, and zero in every other state.
func (b *Breaker) RetryAfter() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.state != Open {
		return 0
	}
	if d := b.cfg.OpenFor - b.now().Sub(b.openedAt); d > 0 {
		return d
	}
	return 0
}
