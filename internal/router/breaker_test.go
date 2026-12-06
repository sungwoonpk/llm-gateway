package router

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *fakeClock { return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newBreaker(clock *fakeClock, changes *[]string) *Breaker {
	return NewBreaker(BreakerConfig{FailureThreshold: 3, OpenFor: 10 * time.Second}, clock.Now, func(from, to State) {
		if changes != nil {
			*changes = append(*changes, from.String()+">"+to.String())
		}
	})
}

func mustAllow(t *testing.T, b *Breaker) {
	t.Helper()
	if !b.Allow() {
		t.Fatalf("the breaker refused in state %s", b.State())
	}
}

func TestBreakerOpensAfterConsecutiveFailures(t *testing.T) {
	clock := newClock()
	var changes []string
	b := newBreaker(clock, &changes)
	for i := 0; i < 2; i++ {
		mustAllow(t, b)
		b.Failure()
	}
	if b.State() != Closed {
		t.Fatalf("two failures of three opened the breaker")
	}
	mustAllow(t, b)
	b.Failure()
	if b.State() != Open || b.Allow() {
		t.Fatalf("state %s", b.State())
	}
	if len(changes) != 1 || changes[0] != "closed>open" {
		t.Fatalf("%v", changes)
	}
}

func TestBreakerSuccessResetsTheCount(t *testing.T) {
	b := newBreaker(newClock(), nil)
	for i := 0; i < 10; i++ {
		mustAllow(t, b)
		b.Failure()
		mustAllow(t, b)
		b.Failure()
		mustAllow(t, b)
		b.Success() // never three in a row
	}
	if b.State() != Closed {
		t.Fatal("failures that were not in a row opened the breaker")
	}
}

func TestBreakerHalfOpenAllowsOneTestAtATime(t *testing.T) {
	clock := newClock()
	var changes []string
	b := newBreaker(clock, &changes)
	for i := 0; i < 3; i++ {
		mustAllow(t, b)
		b.Failure()
	}
	clock.Advance(9 * time.Second)
	if b.Allow() {
		t.Fatal("the open period is not over")
	}
	if got := b.RetryAfter(); got != time.Second {
		t.Fatalf("RetryAfter = %s", got)
	}
	clock.Advance(time.Second)
	mustAllow(t, b) // the test request
	if b.State() != HalfOpen {
		t.Fatalf("state %s", b.State())
	}
	if b.Allow() {
		t.Fatal("a second request must wait while the test is running")
	}
	b.Success()
	if b.State() != Closed {
		t.Fatalf("a successful test should close the breaker, state %s", b.State())
	}
	mustAllow(t, b)
	want := "closed>open open>half-open half-open>closed"
	if got := joinChanges(changes); got != want {
		t.Fatalf("changes %q, want %q", got, want)
	}
}

func joinChanges(c []string) string {
	out := ""
	for i, s := range c {
		if i > 0 {
			out += " "
		}
		out += s
	}
	return out
}

func TestBreakerFailedTestReopens(t *testing.T) {
	clock := newClock()
	b := newBreaker(clock, nil)
	for i := 0; i < 3; i++ {
		mustAllow(t, b)
		b.Failure()
	}
	clock.Advance(10 * time.Second)
	mustAllow(t, b)
	b.Failure()
	if b.State() != Open {
		t.Fatalf("state %s", b.State())
	}
	if b.Allow() {
		t.Fatal("a failed test must start a new open period")
	}
	if got := b.RetryAfter(); got != 10*time.Second {
		t.Fatalf("the new period should be a whole one, got %s", got)
	}
}

func TestBreakerIgnoreReleasesTheTestSlot(t *testing.T) {
	clock := newClock()
	b := newBreaker(clock, nil)
	for i := 0; i < 3; i++ {
		mustAllow(t, b)
		b.Failure()
	}
	clock.Advance(10 * time.Second)
	mustAllow(t, b)
	b.Ignore() // the client left, which says nothing about the provider
	if b.State() != HalfOpen {
		t.Fatalf("state %s", b.State())
	}
	mustAllow(t, b) // so another request may test it
}

func TestBreakerReplacesAStaleTest(t *testing.T) {
	clock := newClock()
	b := newBreaker(clock, nil)
	for i := 0; i < 3; i++ {
		mustAllow(t, b)
		b.Failure()
	}
	clock.Advance(10 * time.Second)
	mustAllow(t, b) // a test that never reports back
	if b.Allow() {
		t.Fatal("the test is still fresh")
	}
	clock.Advance(10 * time.Second)
	mustAllow(t, b) // after another period it is replaced, so one lost report cannot lock the provider out for ever
}

func TestBreakerLateReportsWhileOpenAreIgnored(t *testing.T) {
	clock := newClock()
	b := newBreaker(clock, nil)
	for i := 0; i < 3; i++ {
		mustAllow(t, b)
		b.Failure()
	}
	b.Success() // a stream that finished after the breaker opened must not close it
	b.Failure()
	b.Ignore()
	if b.State() != Open || b.RetryAfter() != 10*time.Second {
		t.Fatalf("state %s, retry after %s", b.State(), b.RetryAfter())
	}
}

func TestBreakerStartedClosesAHalfOpenBreakerButKeepsTheCount(t *testing.T) {
	clock := newClock()
	b := newBreaker(clock, nil)
	mustAllow(t, b)
	b.Failure()
	mustAllow(t, b)
	b.Failure()
	mustAllow(t, b)
	b.Started() // a stream began: not yet proof of anything
	mustAllow(t, b)
	b.Failure() // the third failure in a row, the stream in between did not clear the count
	if b.State() != Open {
		t.Fatalf("state %s", b.State())
	}
	clock.Advance(10 * time.Second)
	mustAllow(t, b)
	b.Started()
	if b.State() != Closed {
		t.Fatalf("a first chunk from the test request should close the breaker, state %s", b.State())
	}
	b.Started() // and in the open state it does nothing
	b2 := newBreaker(clock, nil)
	for i := 0; i < 3; i++ {
		mustAllow(t, b2)
		b2.Failure()
	}
	b2.Started()
	if b2.State() != Open {
		t.Fatal("a late first chunk must not close an open breaker")
	}
}

func TestBreakerRetryAfterIsZeroUnlessOpen(t *testing.T) {
	b := newBreaker(newClock(), nil)
	if b.RetryAfter() != 0 {
		t.Fatal("a closed breaker has nothing to wait for")
	}
}

func TestBreakerObserverMayCallBack(t *testing.T) {
	clock := newClock()
	var b *Breaker
	var sawState State
	b = NewBreaker(BreakerConfig{FailureThreshold: 1, OpenFor: time.Second}, clock.Now, func(_, _ State) { sawState = b.State() })
	mustAllow(t, b)
	b.Failure() // would deadlock if the observer ran under the lock
	if sawState != Open {
		t.Fatalf("observer saw %s", sawState)
	}
}

func TestBreakerIsSafeUnderConcurrency(t *testing.T) {
	b := NewBreaker(BreakerConfig{FailureThreshold: 5, OpenFor: time.Millisecond}, nil, nil)
	var calls atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				if !b.Allow() {
					continue
				}
				calls.Add(1)
				switch (i + g) % 3 {
				case 0:
					b.Success()
				case 1:
					b.Failure()
				default:
					b.Ignore()
				}
				_ = b.State()
				_ = b.RetryAfter()
			}
		}(g)
	}
	wg.Wait()
	if calls.Load() == 0 {
		t.Fatal("nothing was ever allowed")
	}
}

func TestStateStrings(t *testing.T) {
	for s, want := range map[State]string{Closed: "closed", Open: "open", HalfOpen: "half-open", State(9): "unknown"} {
		if s.String() != want {
			t.Errorf("%d -> %q", s, s.String())
		}
	}
}
