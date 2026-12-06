package limiter

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// flaky is a store that can be told to fail, and counts how often it was called.
type flaky struct {
	inner   Store
	failing atomic.Bool
	calls   atomic.Int64
	settled atomic.Int64
}

func (f *flaky) Admit(ctx context.Context, a Admission) (Decision, error) {
	f.calls.Add(1)
	if f.failing.Load() {
		return Decision{}, errors.New("connection refused")
	}
	return f.inner.Admit(ctx, a)
}

func (f *flaky) Settle(ctx context.Context, s Settlement) error {
	f.settled.Add(1)
	if f.failing.Load() {
		return errors.New("connection refused")
	}
	return f.inner.Settle(ctx, s)
}

var lim = Limits{RequestsPerMinute: 2}

func newLimiter(p Policy) (*Limiter, *flaky, *clock, *bytes.Buffer) {
	c := newClock()
	f := &flaky{inner: NewMemory(WithMemoryClock(c.Now))}
	var logs bytes.Buffer
	l := New(Options{Store: f, Policy: p, Cooldown: 5 * time.Second, Now: c.Now,
		Log: slog.New(slog.NewTextHandler(&logs, nil))})
	return l, f, c, &logs
}

func admitN(t *testing.T, l *Limiter, n int) (allowed int, err error) {
	t.Helper()
	for range n {
		tk, d, e := l.Admit(context.Background(), "a", lim, 0, 0)
		if e != nil {
			return allowed, e
		}
		if d.Allowed {
			allowed++
			tk.Settle(0, 0)
		}
	}
	return allowed, nil
}

func TestWithAHealthyStoreTheSharedStoreDecides(t *testing.T) {
	l, f, _, _ := newLimiter(PolicyLocal)
	if n, err := admitN(t, l, 5); err != nil || n != 2 {
		t.Fatalf("admitted %d, want 2 (%v)", n, err)
	}
	if f.calls.Load() != 5 || l.Degraded() {
		t.Fatalf("calls %d, degraded %v", f.calls.Load(), l.Degraded())
	}
}

func TestLocalPolicyKeepsLimitingWhenTheStoreIsDown(t *testing.T) {
	l, f, _, logs := newLimiter(PolicyLocal)
	f.failing.Store(true)
	n, err := admitN(t, l, 5)
	if err != nil || n != 2 {
		t.Fatalf("admitted %d, want 2 from the process's own counter (%v)", n, err)
	}
	if !l.Degraded() {
		t.Fatal("the limiter should report that it is degraded")
	}
	if got := strings.Count(logs.String(), "rate limit store unavailable"); got != 1 {
		t.Fatalf("the outage should be logged once, was logged %d times:\n%s", got, logs.String())
	}
}

func TestAllowPolicyLetsEverythingThrough(t *testing.T) {
	l, f, _, _ := newLimiter(PolicyAllow)
	f.failing.Store(true)
	if n, err := admitN(t, l, 10); err != nil || n != 10 {
		t.Fatalf("admitted %d, want all 10 (%v)", n, err)
	}
}

func TestDenyPolicyRefusesWhileTheStoreIsDown(t *testing.T) {
	l, f, _, _ := newLimiter(PolicyDeny)
	f.failing.Store(true)
	if _, err := admitN(t, l, 1); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("got %v, want ErrUnavailable", err)
	}
}

func TestAFailedStoreIsLeftAloneUntilTheCooldownPasses(t *testing.T) {
	l, f, c, _ := newLimiter(PolicyLocal)
	f.failing.Store(true)
	admitN(t, l, 1)
	admitN(t, l, 1)
	admitN(t, l, 1)
	if f.calls.Load() != 1 {
		t.Fatalf("the store was called %d times during the cooldown, want 1", f.calls.Load())
	}
	c.Advance(6 * time.Second)
	admitN(t, l, 1)
	admitN(t, l, 1)
	if f.calls.Load() != 2 {
		t.Fatalf("after the cooldown exactly one request should probe the store: %d calls", f.calls.Load())
	}
}

func TestTheStoreIsUsedAgainOnceItRecovers(t *testing.T) {
	l, f, c, logs := newLimiter(PolicyLocal)
	f.failing.Store(true)
	admitN(t, l, 1)
	f.failing.Store(false)
	c.Advance(6 * time.Second)
	if n, _ := admitN(t, l, 5); n != 2 {
		t.Fatalf("admitted %d, want 2 from the recovered store", n)
	}
	if l.Degraded() || !strings.Contains(logs.String(), "rate limit store is back") {
		t.Fatalf("the recovery should be noticed and logged:\n%s", logs.String())
	}
}

func TestSettlingIsOnceAndSurvivesACancelledRequest(t *testing.T) {
	c := newClock()
	f := &flaky{inner: NewMemory(WithMemoryClock(c.Now))}
	l := New(Options{Store: f, Now: c.Now})
	lim := Limits{TokensPerMinute: 6000}
	ctx, cancel := context.WithCancel(context.Background())
	tk, d, err := l.Admit(ctx, "a", lim, 4000, 0)
	if err != nil || !d.Allowed {
		t.Fatal(d, err)
	}
	cancel() // the client went away before the answer was done
	tk.Settle(1000, 0)
	tk.Settle(1000, 0)
	if f.settled.Load() != 1 {
		t.Fatalf("settled %d times, want once", f.settled.Load())
	}
	if _, d, _ := l.Admit(context.Background(), "a", lim, 1, 0); d.RemainingTokens != 4999 {
		t.Fatalf("the unused 3000 should have been given back: %+v", d)
	}
}

func TestAReleasedTicketTakesEffectOnceAndSettlingAfterItDoesNothing(t *testing.T) {
	c := newClock()
	f := &flaky{inner: NewMemory(WithMemoryClock(c.Now))}
	l := New(Options{Store: f, Now: c.Now})
	lim := Limits{RequestsPerMinute: 10, TokensPerMinute: 6000}
	tk, _, _ := l.Admit(context.Background(), "a", lim, 4000, 0)
	tk.Release()
	tk.Release()
	tk.Settle(9000, 0) // too late: the admission is already undone
	if f.settled.Load() != 1 {
		t.Fatalf("the store was told %d times, want once", f.settled.Load())
	}
	if _, d, _ := l.Admit(context.Background(), "a", lim, 1, 0); d.RemainingRequests != 9 || d.RemainingTokens != 5999 {
		t.Fatalf("%+v", d)
	}
}

func TestReleasingNothingIsFine(t *testing.T) {
	var tk *Ticket
	tk.Release() // a team without limits has no ticket
	l := New(Options{Store: &flaky{inner: NewMemory()}, Policy: PolicyAllow, Cooldown: time.Second})
	l.primary.(*flaky).failing.Store(true)
	tk, d, err := l.Admit(context.Background(), "a", lim, 0, 0)
	if err != nil || !d.Allowed {
		t.Fatal(d, err)
	}
	tk.Release() // let through unchecked: there is nothing to give back
}

func TestAFailedSettlementLeavesTheEstimateCharged(t *testing.T) {
	l, f, _, logs := newLimiter(PolicyLocal)
	tk, _, _ := l.Admit(context.Background(), "a", Limits{TokensPerMinute: 6000}, 4000, 0)
	f.failing.Store(true)
	tk.Settle(0, 0)
	f.failing.Store(false)
	if _, d, _ := l.Admit(context.Background(), "a", Limits{TokensPerMinute: 6000}, 1, 0); d.RemainingTokens != 1999 {
		t.Fatalf("the estimate should still be charged: %+v", d)
	}
	if !strings.Contains(logs.String(), "could not settle") {
		t.Fatalf("the failure should be logged:\n%s", logs.String())
	}
}

func TestWithoutAStoreTheMemoryStoreIsUsed(t *testing.T) {
	l := New(Options{})
	if n, err := admitN(t, l, 5); err != nil || n != 2 || l.Degraded() {
		t.Fatalf("admitted %d (%v)", n, err)
	}
}

func TestPeriodBounds(t *testing.T) {
	at := time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)
	k, end := PeriodBounds(Day, at)
	if k != "20261231" || !end.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal(k, end)
	}
	k, end = PeriodBounds(Month, at)
	if k != "202612" || !end.Equal(time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatal(k, end)
	}
	// The zone of the clock does not matter: periods are in UTC.
	seoul := time.FixedZone("KST", 9*3600)
	k, _ = PeriodBounds(Day, time.Date(2026, 12, 1, 8, 0, 0, 0, seoul))
	if k != "20261130" {
		t.Fatalf("08:00 in Seoul is still the 30th in UTC, got %s", k)
	}
}

func TestMemoryForgetsIdleTeamsAndOldPeriods(t *testing.T) {
	c := newClock()
	m := NewMemory(WithMemoryClock(c.Now))
	lim := Limits{RequestsPerMinute: 10}
	for _, team := range []string{"a", "b", "c"} {
		if _, err := m.Admit(context.Background(), Admission{Team: team, Limits: lim}); err != nil {
			t.Fatal(err)
		}
	}
	c.Advance(10 * time.Minute)
	if _, err := m.Admit(context.Background(), Admission{Team: "a", Limits: lim}); err != nil {
		t.Fatal(err)
	}
	if len(m.teams) != 1 {
		t.Fatalf("%d teams are still held, want only the active one", len(m.teams))
	}

	b := Limits{BudgetMicros: 100}
	end := c.Now().Add(time.Hour)
	for _, key := range []string{"20260101", "20260102", "20260103"} {
		if _, err := m.Admit(context.Background(), Admission{Team: "a", Limits: b, PeriodKey: key, PeriodEnd: end}); err != nil {
			t.Fatal(err)
		}
		c.Advance(2 * time.Minute) // lets the sweep run each time
	}
	if got := len(m.teams["a"].spent); got != 1 {
		t.Fatalf("%d budget periods are held, want only the newest", got)
	}
}

// slow is a store whose Admit waits until it is told to go on.
type slow struct {
	Store
	started chan struct{}
	release chan struct{}
	calls   atomic.Int64
}

func (s *slow) Admit(ctx context.Context, a Admission) (Decision, error) {
	if s.calls.Add(1) > 1 {
		return Decision{}, errors.New("connection refused") // a second caller must not be held up
	}
	s.started <- struct{}{}
	<-s.release
	return Decision{}, errors.New("connection refused")
}

func TestOnlyOneRequestProbesAStoreThatIsStillDown(t *testing.T) {
	c := newClock()
	f := &flaky{inner: NewMemory(WithMemoryClock(c.Now))}
	f.failing.Store(true)
	l := New(Options{Store: f, Policy: PolicyLocal, Cooldown: 5 * time.Second, Now: c.Now})
	admitN(t, l, 1) // marks the store down
	c.Advance(6 * time.Second)

	s := &slow{started: make(chan struct{}, 10), release: make(chan struct{})}
	l.primary = s
	done := make(chan struct{})
	go func() { admitN(t, l, 1); close(done) }() // the probe, held inside the store
	<-s.started
	// While the probe is in flight, other requests must not pile on to the dead store.
	for range 5 {
		admitN(t, l, 1)
	}
	if s.calls.Load() != 1 {
		t.Fatalf("%d requests reached the store while the probe was in flight, want 1", s.calls.Load())
	}
	close(s.release)
	<-done
}
