package limiter

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
)

// clock is a settable time shared by a store under test.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Now().Truncate(time.Millisecond)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

type backend struct {
	name string
	// make returns a fresh, empty store that reads the given clock.
	make func(t *testing.T, c *clock) Store
}

// backends are the stores that must all behave the same. The real Redis is used when LLM_GATEWAY_TEST_REDIS names
// one, which is what CI does with a service container.
func backends() []backend {
	bs := []backend{
		{"memory", func(_ *testing.T, c *clock) Store { return NewMemory(WithMemoryClock(c.Now)) }},
		{"miniredis", func(t *testing.T, c *clock) Store {
			mr := miniredis.RunT(t)
			r := NewRedis(RedisOptions{Addr: mr.Addr(), Clock: c.Now, Timeout: time.Second})
			t.Cleanup(func() { _ = r.Close() })
			return r
		}},
	}
	if addr := os.Getenv("LLM_GATEWAY_TEST_REDIS"); addr != "" {
		bs = append(bs, backend{"redis", func(t *testing.T, c *clock) Store {
			var b [6]byte
			_, _ = rand.Read(b[:])
			r := NewRedis(RedisOptions{Addr: addr, Clock: c.Now, Timeout: 2 * time.Second, KeyPrefix: "test-" + hex.EncodeToString(b[:])})
			t.Cleanup(func() { _ = r.Close() })
			return r
		}})
	}
	return bs
}

func TestRealRedisIsUsedInCI(t *testing.T) {
	if os.Getenv("CI") != "" && os.Getenv("LLM_GATEWAY_TEST_REDIS") == "" {
		t.Fatal("CI must run the store tests against a real Redis: set LLM_GATEWAY_TEST_REDIS")
	}
}

func forEachBackend(t *testing.T, f func(t *testing.T, s Store, c *clock)) {
	t.Helper()
	for _, b := range backends() {
		t.Run(b.name, func(t *testing.T) {
			c := newClock()
			f(t, b.make(t, c), c)
		})
	}
}

func period() (string, time.Time) { return "20260101", time.Now().Add(24 * time.Hour) }

func admit(t *testing.T, s Store, team string, lim Limits, tokens, cost int64) Decision {
	t.Helper()
	key, end := period()
	d, err := s.Admit(context.Background(), Admission{Team: team, Limits: lim, Tokens: tokens, Cost: cost, PeriodKey: key, PeriodEnd: end})
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func settle(t *testing.T, s Store, team string, lim Limits, resTok, actTok, resCost, actCost int64) {
	t.Helper()
	key, end := period()
	err := s.Settle(context.Background(), Settlement{Team: team, Limits: lim, PeriodKey: key, PeriodEnd: end,
		ReservedTokens: resTok, ActualTokens: actTok, ReservedCost: resCost, ActualCost: actCost})
	if err != nil {
		t.Fatal(err)
	}
}

func release(t *testing.T, s Store, team string, lim Limits, resTok, resCost int64) {
	t.Helper()
	key, end := period()
	err := s.Settle(context.Background(), Settlement{Team: team, Limits: lim, PeriodKey: key, PeriodEnd: end,
		ReservedTokens: resTok, ReservedCost: resCost, Release: true})
	if err != nil {
		t.Fatal(err)
	}
}

func TestUnlimitedChargesNothing(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store, _ *clock) {
		for range 100 {
			d := admit(t, s, "a", Limits{}, 1000, 1000)
			if !d.Allowed || d.RemainingRequests != -1 || d.RemainingTokens != -1 || d.BudgetRemaining != -1 {
				t.Fatalf("an unlimited team was limited: %+v", d)
			}
		}
	})
}

func TestRequestsPerMinute(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store, c *clock) {
		lim := Limits{RequestsPerMinute: 60}
		for i := range 60 {
			d := admit(t, s, "a", lim, 0, 0)
			if !d.Allowed || d.RemainingRequests != int64(59-i) {
				t.Fatalf("request %d: %+v", i+1, d)
			}
		}
		d := admit(t, s, "a", lim, 0, 0)
		if d.Allowed || d.Reason != ReasonRequests || d.RetryAfter != time.Second {
			t.Fatalf("the 61st request should wait one second for the requests limit: %+v", d)
		}
		c.Advance(time.Second)
		if d := admit(t, s, "a", lim, 0, 0); !d.Allowed {
			t.Fatalf("a second later one request should fit again: %+v", d)
		}
		if d := admit(t, s, "a", lim, 0, 0); d.Allowed {
			t.Fatalf("only one request refills per second at 60 a minute: %+v", d)
		}
		c.Advance(30 * time.Second)
		for i := range 30 {
			if d := admit(t, s, "a", lim, 0, 0); !d.Allowed {
				t.Fatalf("after half a minute 30 requests should fit, number %d did not: %+v", i+1, d)
			}
		}
		if d := admit(t, s, "a", lim, 0, 0); d.Allowed {
			t.Fatal("the 31st request after half a minute should not fit")
		}
		c.Advance(10 * time.Minute)
		if d := admit(t, s, "a", lim, 0, 0); !d.Allowed || d.RemainingRequests != 59 {
			t.Fatalf("a bucket never holds more than one minute: %+v", d)
		}
	})
}

func TestTokensPerMinute(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store, c *clock) {
		lim := Limits{TokensPerMinute: 6000}
		if d := admit(t, s, "a", lim, 4000, 0); !d.Allowed || d.RemainingTokens != 2000 {
			t.Fatalf("%+v", d)
		}
		d := admit(t, s, "a", lim, 4000, 0)
		if d.Allowed || d.Reason != ReasonTokens || d.RetryAfter != 20*time.Second || d.RemainingTokens != 2000 {
			t.Fatalf("4000 more tokens need 20 s of refill at 100 a second: %+v", d)
		}
		c.Advance(20 * time.Second)
		if d := admit(t, s, "a", lim, 4000, 0); !d.Allowed {
			t.Fatalf("after the wait it should fit: %+v", d)
		}
	})
}

func TestARequestBiggerThanTheBucketRunsWhenTheBucketIsFull(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store, c *clock) {
		lim := Limits{TokensPerMinute: 6000}
		if d := admit(t, s, "a", lim, 50000, 0); !d.Allowed || d.RemainingTokens != 0 {
			t.Fatalf("an oversized request should be charged one bucket and run: %+v", d)
		}
		if d := admit(t, s, "a", lim, 1, 0); d.Allowed {
			t.Fatal("the bucket is empty after it")
		}
		c.Advance(time.Minute)
		if d := admit(t, s, "a", lim, 50000, 0); !d.Allowed {
			t.Fatalf("and it runs again a minute later: %+v", d)
		}
	})
}

func TestARefusalChargesNothing(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store, _ *clock) {
		lim := Limits{RequestsPerMinute: 10, TokensPerMinute: 100, BudgetMicros: 1000}
		if d := admit(t, s, "a", lim, 100, 100); !d.Allowed {
			t.Fatalf("%+v", d)
		}
		// Refused by tokens: the request bucket must not lose one.
		d := admit(t, s, "a", lim, 100, 100)
		if d.Allowed || d.Reason != ReasonTokens || d.RemainingRequests != 9 {
			t.Fatalf("%+v", d)
		}
		d = admit(t, s, "a", lim, 100, 100)
		if d.RemainingRequests != 9 {
			t.Fatalf("refusals used up requests: %+v", d)
		}
		// Refused by the budget: neither bucket may lose anything.
		settle(t, s, "a", lim, 100, 0, 100, 0) // gives back everything
		d = admit(t, s, "a", lim, 1, 5000)
		if d.Allowed || d.Reason != ReasonBudget || d.BudgetRemaining != 1000 {
			t.Fatalf("%+v", d)
		}
		d = admit(t, s, "a", lim, 1, 10)
		if !d.Allowed || d.RemainingRequests != 8 || d.RemainingTokens != 99 || d.BudgetRemaining != 990 {
			t.Fatalf("a refused request charged something: %+v", d)
		}
	})
}

func TestSettleGivesBackWhatWasNotUsed(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store, _ *clock) {
		lim := Limits{TokensPerMinute: 6000}
		admit(t, s, "a", lim, 4000, 0)
		settle(t, s, "a", lim, 4000, 1000, 0, 0)
		if d := admit(t, s, "a", lim, 1, 0); d.RemainingTokens != 4999 {
			t.Fatalf("5000 should have been left before this request took one: %+v", d)
		}
	})
}

func TestSettleChargesWhatWasOverrun(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store, c *clock) {
		lim := Limits{TokensPerMinute: 6000}
		admit(t, s, "a", lim, 1000, 0)
		settle(t, s, "a", lim, 1000, 8000, 0, 0)
		// 5000 - 7000 is below zero, so the next request waits for it to refill.
		d := admit(t, s, "a", lim, 100, 0)
		if d.Allowed || d.Reason != ReasonTokens || d.RetryAfter != 21*time.Second {
			t.Fatalf("an overrun should be paid back before the next request: %+v", d)
		}
		c.Advance(21 * time.Second)
		if d := admit(t, s, "a", lim, 100, 0); !d.Allowed {
			t.Fatalf("%+v", d)
		}
	})
}

func TestTheDebtIsLimitedToOneBucket(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store, _ *clock) {
		lim := Limits{TokensPerMinute: 6000}
		admit(t, s, "a", lim, 1000, 0)
		settle(t, s, "a", lim, 1000, 1_000_000, 0, 0)
		d := admit(t, s, "a", lim, 1, 0)
		// -6000 at worst, so one token is 6001 tokens of refill away: 60.01 s.
		if d.Allowed || d.RetryAfter != 60010*time.Millisecond {
			t.Fatalf("%+v", d)
		}
	})
}

func TestBudget(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store, _ *clock) {
		lim := Limits{BudgetMicros: 1_000_000}
		for i := range 2 {
			d := admit(t, s, "a", lim, 0, 400_000)
			if !d.Allowed || d.BudgetRemaining != int64(600_000-i*400_000) {
				t.Fatalf("reservation %d: %+v", i+1, d)
			}
		}
		d := admit(t, s, "a", lim, 0, 400_000)
		if d.Allowed || d.Reason != ReasonBudget || d.BudgetRemaining != 200_000 || d.RetryAfter != 0 || d.BudgetResets.IsZero() {
			t.Fatalf("a third reservation should not fit: %+v", d)
		}
		// Each answer cost far less than the worst case.
		settle(t, s, "a", lim, 0, 0, 400_000, 100_000)
		settle(t, s, "a", lim, 0, 0, 400_000, 100_000)
		if d := admit(t, s, "a", lim, 0, 400_000); !d.Allowed || d.BudgetRemaining != 400_000 {
			t.Fatalf("200000 spent and 400000 reserved leaves 400000: %+v", d)
		}
		// Another team has its own budget.
		if d := admit(t, s, "b", lim, 0, 900_000); !d.Allowed {
			t.Fatalf("%+v", d)
		}
	})
}

func TestABudgetStartsAgainInANewPeriod(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store, _ *clock) {
		lim := Limits{BudgetMicros: 100}
		end := time.Now().Add(24 * time.Hour)
		a := Admission{Team: "a", Limits: lim, Cost: 100, PeriodKey: "20260101", PeriodEnd: end}
		if d, err := s.Admit(context.Background(), a); err != nil || !d.Allowed {
			t.Fatal(d, err)
		}
		if d, err := s.Admit(context.Background(), a); err != nil || d.Allowed {
			t.Fatal("the budget is spent", d, err)
		}
		a.PeriodKey = "20260102"
		if d, err := s.Admit(context.Background(), a); err != nil || !d.Allowed {
			t.Fatal("the next day has a new budget", d, err)
		}
	})
}

func TestSpendNeverGoesBelowZero(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store, _ *clock) {
		lim := Limits{BudgetMicros: 1000}
		admit(t, s, "a", lim, 0, 100)
		settle(t, s, "a", lim, 0, 0, 500, 0) // a refund of more than was ever charged
		if d := admit(t, s, "a", lim, 0, 100); d.BudgetRemaining != 900 {
			t.Fatalf("%+v", d)
		}
	})
}

func TestConcurrentAdmissionsNeverExceedTheLimit(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store, _ *clock) {
		lim := Limits{RequestsPerMinute: 20, BudgetMicros: 1000}
		var allowed atomic.Int64
		var wg sync.WaitGroup
		for range 60 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				key, end := period()
				d, err := s.Admit(context.Background(), Admission{Team: "a", Limits: lim, Cost: 100, PeriodKey: key, PeriodEnd: end})
				if err != nil {
					t.Error(err)
				} else if d.Allowed {
					allowed.Add(1)
				}
			}()
		}
		wg.Wait()
		// 20 by the bucket, and 10 by the budget: the tighter one decides.
		if allowed.Load() != 10 {
			t.Fatalf("%d admitted, want exactly 10", allowed.Load())
		}
	})
}

func TestReleaseGivesBackTheRequestAndEverythingReserved(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store, _ *clock) {
		lim := Limits{RequestsPerMinute: 10, TokensPerMinute: 1000, BudgetMicros: 1000}
		// Not a full bucket: the give-back must be exactly one request, not zero and not two.
		for range 3 {
			admit(t, s, "a", lim, 0, 0)
		}
		if d := admit(t, s, "a", lim, 500, 300); !d.Allowed || d.RemainingRequests != 6 {
			t.Fatalf("%+v", d)
		}
		release(t, s, "a", lim, 500, 300)
		d := admit(t, s, "a", lim, 1, 0)
		if !d.Allowed || d.RemainingRequests != 6 || d.RemainingTokens != 999 || d.BudgetRemaining != 1000 {
			t.Fatalf("a released admission should leave no trace: %+v", d)
		}
	})
}

func TestAnOrdinarySettlementKeepsTheRequestCharged(t *testing.T) {
	// The other half of the rule above: a request that ran and failed is still a request.
	forEachBackend(t, func(t *testing.T, s Store, _ *clock) {
		lim := Limits{RequestsPerMinute: 10}
		admit(t, s, "a", lim, 0, 0)
		settle(t, s, "a", lim, 0, 0, 0, 0)
		if d := admit(t, s, "a", lim, 0, 0); d.RemainingRequests != 8 {
			t.Fatalf("%+v", d)
		}
	})
}

func TestReleaseNeverFillsABucketBeyondItsCapacity(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store, c *clock) {
		lim := Limits{RequestsPerMinute: 10}
		admit(t, s, "a", lim, 0, 0)
		c.Advance(time.Minute) // refilled to the top again
		release(t, s, "a", lim, 0, 0)
		if d := admit(t, s, "a", lim, 0, 0); d.RemainingRequests != 9 {
			t.Fatalf("a bucket holds one minute and no more: %+v", d)
		}
	})
}

func TestReleaseOfALimitThatIsNotSetDoesNothing(t *testing.T) {
	forEachBackend(t, func(t *testing.T, s Store, _ *clock) {
		lim := Limits{TokensPerMinute: 1000}
		admit(t, s, "a", lim, 400, 0)
		release(t, s, "a", lim, 400, 0)
		if d := admit(t, s, "a", lim, 1, 0); !d.Allowed || d.RemainingRequests != -1 || d.RemainingTokens != 999 {
			t.Fatalf("%+v", d)
		}
	})
}
