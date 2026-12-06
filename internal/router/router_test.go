package router

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
)

// --- fakes -----------------------------------------------------------------------------------------------------------

// fake is a provider that plays back a script: each call takes the next outcome, and the last one repeats.
type fake struct {
	name   string
	mu     sync.Mutex
	script []error // nil means success
	calls  int
	stream func(call int) (chat.Stream, error)
}

func (f *fake) Name() string { return f.name }

func (f *fake) next() (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	i := f.calls - 1
	if len(f.script) == 0 {
		return f.calls, nil
	}
	if i >= len(f.script) {
		i = len(f.script) - 1
	}
	return f.calls, f.script[i]
}

func (f *fake) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fake) Chat(ctx context.Context, _ *chat.Request, _ string) (*chat.Response, error) {
	_, err := f.next()
	if err != nil {
		return nil, err
	}
	return &chat.Response{Body: []byte(`{"from":"` + f.name + `"}`)}, nil
}

func (f *fake) Stream(ctx context.Context, _ *chat.Request, _ string) (chat.Stream, error) {
	n, err := f.next()
	if err != nil {
		return nil, err
	}
	if f.stream != nil {
		return f.stream(n)
	}
	return newStream(f.name, nil), nil
}

// fakeStream yields its chunks, then ends with err, or with io.EOF when err is nil.
type fakeStream struct {
	chunks []string
	err    error
	closed atomic.Bool
}

func newStream(name string, err error, chunks ...string) *fakeStream {
	if len(chunks) == 0 {
		chunks = []string{name + "-1", name + "-2"}
	}
	return &fakeStream{chunks: chunks, err: err}
}

func (s *fakeStream) Recv() (chat.Chunk, error) {
	if len(s.chunks) > 0 {
		c := s.chunks[0]
		s.chunks = s.chunks[1:]
		return chat.Chunk{Data: []byte(c)}, nil
	}
	if s.err != nil {
		return chat.Chunk{}, s.err
	}
	return chat.Chunk{}, io.EOF
}

func (s *fakeStream) Close() error { s.closed.Store(true); return nil }

func httpErr(status int) error { return &chat.UpstreamError{Status: status} }
func httpErrAfter(status int, d time.Duration) error {
	return &chat.UpstreamError{Status: status, RetryAfter: d}
}

type netTimeout struct{}

func (netTimeout) Error() string   { return "i/o timeout" }
func (netTimeout) Timeout() bool   { return true }
func (netTimeout) Temporary() bool { return true }

var (
	errRefused = &chat.UpstreamError{Err: errors.New("connection refused")}
	errTimeout = &chat.UpstreamError{Err: net.Error(netTimeout{})}
)

// --- harness ---------------------------------------------------------------------------------------------------------

type rig struct {
	t      *testing.T
	r      *Router
	clock  *fakeClock
	sleeps []time.Duration
	events []string
	mu     sync.Mutex
}

func defaultPolicy() Policy {
	return Policy{
		MaxAttemptsPerTarget: 2,
		MaxTotalAttempts:     4,
		BackoffInitial:       100 * time.Millisecond,
		BackoffMax:           2 * time.Second,
		Breaker:              BreakerConfig{FailureThreshold: 3, OpenFor: 10 * time.Second},
		RetryBudget:          BudgetConfig{Ratio: 0.1, Max: 10},
	}
}

func newRig(t *testing.T, policy Policy, providers ...string) *rig {
	t.Helper()
	g := &rig{t: t, clock: newClock()}
	g.r = New(policy, providers,
		WithClock(g.clock.Now),
		WithRand(func() float64 { return 0.5 }),
		WithSleep(func(ctx context.Context, d time.Duration) error {
			g.mu.Lock()
			g.sleeps = append(g.sleeps, d)
			g.mu.Unlock()
			return ctx.Err()
		}),
		OnBreakerChange(func(p string, from, to State) {
			g.mu.Lock()
			g.events = append(g.events, fmt.Sprintf("%s:%s>%s", p, from, to))
			g.mu.Unlock()
		}))
	return g
}

func (g *rig) chat(ctx context.Context, fakes ...*fake) (*chat.Response, Result, error) {
	g.t.Helper()
	return g.r.Chat(ctx, nil, targets(fakes...))
}

func targets(fakes ...*fake) []Target {
	var out []Target
	for _, f := range fakes {
		out = append(out, Target{Provider: f, Name: f.name, Model: "m-" + f.name})
	}
	return out
}

func attempts(res Result) string { return strings.Join(res.AttemptLog(), " ") }

func (g *rig) breaker(name string) State { return g.r.state[name].breaker.State() }

// --- tests -----------------------------------------------------------------------------------------------------------

func TestFirstTargetAnswers(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	a, b := &fake{name: "a"}, &fake{name: "b"}
	resp, res, err := g.chat(context.Background(), a, b)
	if err != nil {
		t.Fatal(err)
	}
	if string(resp.Body) != `{"from":"a"}` || res.Provider != "a" || res.Model != "m-a" || res.Fallback || attempts(res) != "a:ok" {
		t.Fatalf("%s %+v", resp.Body, res)
	}
	if b.Calls() != 0 || len(g.sleeps) != 0 {
		t.Fatal("nothing else should have been touched")
	}
}

func TestRetriesTheSameProviderOnceAfterABackoff(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	a, b := &fake{name: "a", script: []error{httpErr(503), nil}}, &fake{name: "b"}
	_, res, err := g.chat(context.Background(), a, b)
	if err != nil {
		t.Fatal(err)
	}
	if res.Provider != "a" || res.Fallback || attempts(res) != "a:http_503 a:ok" || a.Calls() != 2 {
		t.Fatalf("%+v", res)
	}
	if len(g.sleeps) != 1 || g.sleeps[0] != 50*time.Millisecond { // half of the first ceiling, 100ms
		t.Fatalf("sleeps %v", g.sleeps)
	}
}

func TestFallsBackWhenRetriesRunOut(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	a, b := &fake{name: "a", script: []error{httpErr(500)}}, &fake{name: "b"}
	_, res, err := g.chat(context.Background(), a, b)
	if err != nil {
		t.Fatal(err)
	}
	if res.Provider != "b" || !res.Fallback || res.Model != "m-b" || attempts(res) != "a:http_500 a:http_500 b:ok" {
		t.Fatalf("%+v", res)
	}
}

func TestBackoffGrowsAndIsCapped(t *testing.T) {
	p := defaultPolicy()
	p.MaxAttemptsPerTarget, p.MaxTotalAttempts, p.BackoffMax = 5, 10, 300*time.Millisecond
	p.Breaker.FailureThreshold = 1000
	g := newRig(t, p, "a")
	a := &fake{name: "a", script: []error{httpErr(500), httpErr(500), httpErr(500), httpErr(500), nil}}
	if _, _, err := g.chat(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	// Ceilings 100, 200, 300 (capped), 300; the fake random source always picks half.
	want := []time.Duration{50 * time.Millisecond, 100 * time.Millisecond, 150 * time.Millisecond, 150 * time.Millisecond}
	if fmt.Sprint(g.sleeps) != fmt.Sprint(want) {
		t.Fatalf("sleeps %v, want %v", g.sleeps, want)
	}
}

func TestJitterSpreadsTheWait(t *testing.T) {
	r := New(defaultPolicy(), nil, WithRand(func() float64 { return 0 }))
	if r.backoff(0) != 0 {
		t.Fatal("full jitter can be as short as nothing")
	}
	r = New(defaultPolicy(), nil, WithRand(func() float64 { return 0.999999 }))
	if d := r.backoff(0); d < 99*time.Millisecond || d >= 100*time.Millisecond {
		t.Fatalf("the longest first wait is just under the ceiling, got %s", d)
	}
	if d := r.backoff(50); d >= 2*time.Second {
		t.Fatalf("a huge retry count must stay under the cap, got %s", d)
	}
}

func TestRetryAfterIsHonouredWhenItIsShort(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a")
	a := &fake{name: "a", script: []error{httpErrAfter(503, time.Second), nil}}
	if _, _, err := g.chat(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if len(g.sleeps) != 1 || g.sleeps[0] != time.Second {
		t.Fatalf("the provider asked for a second, slept %v", g.sleeps)
	}
}

func TestRetryAfterBeyondTheCapMeansMoveOn(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	a, b := &fake{name: "a", script: []error{httpErrAfter(503, time.Minute)}}, &fake{name: "b"}
	_, res, err := g.chat(context.Background(), a, b)
	if err != nil {
		t.Fatal(err)
	}
	if a.Calls() != 1 || res.Provider != "b" || len(g.sleeps) != 0 {
		t.Fatalf("a: %d calls, sleeps %v, %s", a.Calls(), g.sleeps, attempts(res))
	}
}

func TestClientErrorsAreNotRetriedAndNotPassedOn(t *testing.T) {
	for _, status := range []int{400, 413, 422} {
		g := newRig(t, defaultPolicy(), "a", "b")
		a, b := &fake{name: "a", script: []error{httpErr(status)}}, &fake{name: "b"}
		_, res, err := g.chat(context.Background(), a, b)
		var ue *chat.UpstreamError
		if !errors.As(err, &ue) || ue.Status != status {
			t.Fatalf("%d: %v", status, err)
		}
		var ex *ExhaustedError
		if errors.As(err, &ex) {
			t.Fatalf("%d: a client error is returned as it is, not as exhaustion", status)
		}
		if a.Calls() != 1 || b.Calls() != 0 || attempts(res) != fmt.Sprintf("a:http_%d", status) {
			t.Fatalf("%d: a %d calls, b %d calls, %s", status, a.Calls(), b.Calls(), attempts(res))
		}
	}
}

func TestClientErrorsDoNotCountAgainstTheProvider(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a")
	a := &fake{name: "a", script: []error{httpErr(400)}}
	for i := 0; i < 10; i++ {
		g.chat(context.Background(), a)
	}
	if g.breaker("a") != Closed {
		t.Fatal("a provider that answers 400 is healthy")
	}
}

func TestRateLimitedMovesStraightToTheNextProvider(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	a, b := &fake{name: "a", script: []error{httpErrAfter(429, 500*time.Millisecond)}}, &fake{name: "b"}
	_, res, err := g.chat(context.Background(), a, b)
	if err != nil {
		t.Fatal(err)
	}
	if a.Calls() != 1 || res.Provider != "b" || len(g.sleeps) != 0 || attempts(res) != "a:http_429 b:ok" {
		t.Fatalf("a %d calls, sleeps %v, %s", a.Calls(), g.sleeps, attempts(res))
	}
}

func TestRateLimitedOnTheLastProviderWaitsIfItIsShort(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a")
	a := &fake{name: "a", script: []error{httpErrAfter(429, 500*time.Millisecond), nil}}
	if _, _, err := g.chat(context.Background(), a); err != nil {
		t.Fatal(err)
	}
	if len(g.sleeps) != 1 || g.sleeps[0] != 500*time.Millisecond {
		t.Fatalf("sleeps %v", g.sleeps)
	}
}

func TestRateLimitedWithALongWaitGivesUp(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a")
	a := &fake{name: "a", script: []error{httpErrAfter(429, time.Minute)}}
	_, _, err := g.chat(context.Background(), a)
	var ue *chat.UpstreamError
	if !errors.As(err, &ue) || ue.Status != 429 || ue.RetryAfter != time.Minute {
		t.Fatalf("the caller should see the 429 and its Retry-After: %v", err)
	}
	if a.Calls() != 1 || len(g.sleeps) != 0 {
		t.Fatalf("%d calls, sleeps %v", a.Calls(), g.sleeps)
	}
}

func TestRateLimitingDoesNotOpenTheBreaker(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	a, b := &fake{name: "a", script: []error{httpErr(429)}}, &fake{name: "b"}
	for i := 0; i < 20; i++ {
		g.chat(context.Background(), a, b)
	}
	if g.breaker("a") != Closed || a.Calls() != 20 {
		t.Fatalf("a busy provider is not a broken one: %s after %d calls", g.breaker("a"), a.Calls())
	}
}

func TestProviderRefusalsMoveOnWithoutRetrying(t *testing.T) {
	for _, status := range []int{401, 403, 404} {
		g := newRig(t, defaultPolicy(), "a", "b")
		a, b := &fake{name: "a", script: []error{httpErr(status)}}, &fake{name: "b"}
		_, res, err := g.chat(context.Background(), a, b)
		if err != nil {
			t.Fatal(err)
		}
		if a.Calls() != 1 || res.Provider != "b" {
			t.Fatalf("%d: a %d calls, answered by %s", status, a.Calls(), res.Provider)
		}
	}
}

func TestProviderRefusalsOpenTheBreaker(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	a, b := &fake{name: "a", script: []error{httpErr(401)}}, &fake{name: "b"}
	for i := 0; i < 5; i++ {
		g.chat(context.Background(), a, b)
	}
	if a.Calls() != 3 || g.breaker("a") != Open {
		t.Fatalf("a wrong key fails every time, so the breaker should stop calling after 3: %d calls, %s", a.Calls(), g.breaker("a"))
	}
}

func TestTimeoutsAreNotRetriedOnTheSameProvider(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	a, b := &fake{name: "a", script: []error{errTimeout}}, &fake{name: "b"}
	_, res, err := g.chat(context.Background(), a, b)
	if err != nil {
		t.Fatal(err)
	}
	if a.Calls() != 1 || res.Provider != "b" || attempts(res) != "a:timeout b:ok" || len(g.sleeps) != 0 {
		t.Fatalf("a %d calls, %s, sleeps %v", a.Calls(), attempts(res), g.sleeps)
	}
}

func TestConnectionFailuresAreRetried(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a")
	a := &fake{name: "a", script: []error{errRefused, nil}}
	_, res, err := g.chat(context.Background(), a)
	if err != nil || attempts(res) != "a:unreachable a:ok" {
		t.Fatalf("%v %s", err, attempts(res))
	}
}

func TestUnsupportedRequestsMoveOnAndSayNothingAboutHealth(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	a := &fake{name: "a", script: []error{&chat.UnsupportedError{Provider: "a", Feature: "tools"}}}
	b := &fake{name: "b"}
	for i := 0; i < 10; i++ {
		_, res, err := g.chat(context.Background(), a, b)
		if err != nil || res.Provider != "b" || attempts(res) != "a:unsupported b:ok" {
			t.Fatalf("%v %s", err, attempts(res))
		}
	}
	if g.breaker("a") != Closed {
		t.Fatal("a provider that cannot do something is not a provider that is down")
	}
}

func exhausted(t *testing.T, err error) *ExhaustedError {
	t.Helper()
	var ex *ExhaustedError
	if !errors.As(err, &ex) {
		t.Fatalf("expected an ExhaustedError, got %T: %v", err, err)
	}
	return ex
}

func TestExhaustionReportsTheLastRealFailure(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	a, b := &fake{name: "a", script: []error{httpErr(500)}}, &fake{name: "b", script: []error{httpErr(502)}}
	_, res, err := g.chat(context.Background(), a, b)
	ex := exhausted(t, err)
	var ue *chat.UpstreamError
	if !errors.As(err, &ue) || ue.Status != 502 {
		t.Fatalf("the error of the last provider should show through: %v", err)
	}
	if ex.Last != ue || ex.Unsupported() != nil || attempts(res) != "a:http_500 a:http_500 b:http_502 b:http_502" {
		t.Fatalf("%+v %s", ex, attempts(res))
	}
	if !strings.Contains(err.Error(), "every provider failed") {
		t.Fatalf("%v", err)
	}
}

func TestExhaustionByUnsupportedAloneIsAClientMatter(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	un := &chat.UnsupportedError{Provider: "a", Feature: "tools"}
	a, b := &fake{name: "a", script: []error{un}}, &fake{name: "b", script: []error{&chat.UnsupportedError{Provider: "b", Feature: "tools"}}}
	_, _, err := g.chat(context.Background(), a, b)
	ex := exhausted(t, err)
	if ex.Last != nil || ex.Unsupported() != un {
		t.Fatalf("%+v", ex)
	}
	if !strings.Contains(err.Error(), "tools is not supported") {
		t.Fatalf("%v", err)
	}
}

func TestAFailureOutranksAnUnsupportedFeature(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	a := &fake{name: "a", script: []error{httpErr(503)}}
	b := &fake{name: "b", script: []error{&chat.UnsupportedError{Provider: "b", Feature: "tools"}}}
	_, _, err := g.chat(context.Background(), a, b)
	ex := exhausted(t, err)
	if ex.Last == nil || ex.Unsupported() != nil {
		t.Fatalf("a provider that is down is the more useful thing to report: %+v", ex)
	}
}

func TestCircuitOpenAndUnsupportedIsUnavailableNotUnsupported(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	a := &fake{name: "a", script: []error{httpErr(500)}}
	b := &fake{name: "b", script: []error{&chat.UnsupportedError{Provider: "b", Feature: "tools"}}}
	for i := 0; i < 3; i++ {
		g.chat(context.Background(), a, b)
	}
	if g.breaker("a") != Open {
		t.Fatalf("setup: %s", g.breaker("a"))
	}
	_, _, err := g.chat(context.Background(), a, b)
	ex := exhausted(t, err)
	if ex.Last != nil || ex.Unsupported() != nil || ex.RetryAfter <= 0 {
		t.Fatalf("an open breaker means the request might have been served: %+v", ex)
	}
}

func TestTheBreakerSkipsAProviderThatIsDown(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	a, b := &fake{name: "a", script: []error{httpErr(503)}}, &fake{name: "b"}
	// Three failures open it: the first request spends two attempts on a, the second a third.
	g.chat(context.Background(), a, b)
	g.chat(context.Background(), a, b)
	if g.breaker("a") != Open {
		t.Fatalf("state %s after %d failures", g.breaker("a"), a.Calls())
	}
	calls := a.Calls()
	_, res, err := g.chat(context.Background(), a, b)
	if err != nil {
		t.Fatal(err)
	}
	// The only wait was the one before the retry of the first request: the failure that opened the breaker did not
	// wait for a retry that could not happen, and the request after it did not wait at all.
	if a.Calls() != calls || attempts(res) != "a:circuit_open b:ok" || len(g.sleeps) != 1 {
		t.Fatalf("a was called %d times more, %s, sleeps %v", a.Calls()-calls, attempts(res), g.sleeps)
	}
	if got := strings.Join(g.events, " "); got != "a:closed>open" {
		t.Fatalf("events %q", got)
	}
}

func TestTheBreakerLetsATestRequestThroughAndRecovers(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	a, b := &fake{name: "a", script: []error{httpErr(503), httpErr(503), httpErr(503), nil}}, &fake{name: "b"}
	g.chat(context.Background(), a, b)
	g.chat(context.Background(), a, b)
	if g.breaker("a") != Open {
		t.Fatal("setup")
	}
	g.clock.Advance(10 * time.Second)
	_, res, err := g.chat(context.Background(), a, b)
	if err != nil || res.Provider != "a" || res.Fallback || g.breaker("a") != Closed {
		t.Fatalf("%v %+v %s", err, res, g.breaker("a"))
	}
	want := "a:closed>open a:open>half-open a:half-open>closed"
	if got := strings.Join(g.events, " "); got != want {
		t.Fatalf("events %q, want %q", got, want)
	}
}

func TestAFailedTestKeepsTheProviderOut(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	a, b := &fake{name: "a", script: []error{httpErr(503)}}, &fake{name: "b"}
	g.chat(context.Background(), a, b)
	g.chat(context.Background(), a, b)
	g.clock.Advance(10 * time.Second)
	calls := a.Calls()
	_, res, err := g.chat(context.Background(), a, b)
	if err != nil || res.Provider != "b" {
		t.Fatalf("%v %+v", err, res)
	}
	if a.Calls() != calls+1 {
		t.Fatalf("one test request should have been made, got %d", a.Calls()-calls)
	}
	if g.breaker("a") != Open {
		t.Fatalf("%s", g.breaker("a"))
	}
	if !strings.Contains(attempts(res), "a:http_503 a:circuit_open b:ok") {
		t.Fatalf("a failed test must not be retried: %s", attempts(res))
	}
}

func TestEveryBreakerOpen(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	a, b := &fake{name: "a", script: []error{httpErr(500)}}, &fake{name: "b", script: []error{httpErr(500)}}
	for i := 0; i < 4; i++ {
		g.chat(context.Background(), a, b)
	}
	if g.breaker("a") != Open || g.breaker("b") != Open {
		t.Fatalf("setup: %s %s", g.breaker("a"), g.breaker("b"))
	}
	ca, cb := a.Calls(), b.Calls()
	_, res, err := g.chat(context.Background(), a, b)
	ex := exhausted(t, err)
	if a.Calls() != ca || b.Calls() != cb {
		t.Fatal("no provider should be called when every breaker is open")
	}
	if ex.Last != nil || ex.RetryAfter <= 0 || ex.RetryAfter > 10*time.Second || attempts(res) != "a:circuit_open b:circuit_open" {
		t.Fatalf("%+v %s", ex, attempts(res))
	}
	if !strings.Contains(err.Error(), "every provider is unavailable") {
		t.Fatalf("%v", err)
	}
}

func TestRetryBudgetStopsRetriesButNotFailover(t *testing.T) {
	p := defaultPolicy()
	p.RetryBudget = BudgetConfig{Ratio: 0, Max: 2}
	p.Breaker.FailureThreshold = 1000 // keep the breaker out of this
	g := newRig(t, p, "a", "b")
	a, b := &fake{name: "a", script: []error{httpErr(500)}}, &fake{name: "b"}
	var logs []string
	for i := 0; i < 4; i++ {
		_, res, err := g.chat(context.Background(), a, b)
		if err != nil || res.Provider != "b" {
			t.Fatalf("request %d: %v %s", i, err, res.Provider)
		}
		logs = append(logs, attempts(res))
	}
	want := []string{
		"a:http_500 a:http_500 b:ok", // two retries in the allowance...
		"a:http_500 a:http_500 b:ok",
		"a:http_500 a:retry_budget_exhausted b:ok", // ...then none, but b still answers
		"a:http_500 a:retry_budget_exhausted b:ok",
	}
	for i := range want {
		if logs[i] != want[i] {
			t.Fatalf("request %d: %q, want %q", i, logs[i], want[i])
		}
	}
	if a.Calls() != 6 {
		t.Fatalf("a was called %d times", a.Calls())
	}
}

func TestTrafficEarnsRetries(t *testing.T) {
	p := defaultPolicy()
	p.RetryBudget = BudgetConfig{Ratio: 0.5, Max: 1}
	p.Breaker.FailureThreshold = 1000
	g := newRig(t, p, "a")
	a := &fake{name: "a", script: []error{httpErr(500), nil, nil, httpErr(500), nil}}
	var logs []string
	for i := 0; i < 3; i++ {
		_, res, _ := g.chat(context.Background(), a)
		logs = append(logs, attempts(res))
	}
	// The first failure spends the one retry the allowance started with. The ok that follows earns 0.5 and the next
	// request's own deposit earns another 0.5, which is exactly enough for the second retry.
	want := []string{"a:http_500 a:ok", "a:ok", "a:http_500 a:ok"}
	for i := range want {
		if logs[i] != want[i] {
			t.Fatalf("%q, want %q", logs, want)
		}
	}
}

func TestTotalAttemptsAreCapped(t *testing.T) {
	p := defaultPolicy()
	p.MaxTotalAttempts = 3
	p.Breaker.FailureThreshold = 1000
	g := newRig(t, p, "a", "b", "c")
	a, b, c := &fake{name: "a", script: []error{httpErr(500)}}, &fake{name: "b", script: []error{httpErr(500)}}, &fake{name: "c"}
	_, res, err := g.chat(context.Background(), a, b, c)
	exhausted(t, err)
	if a.Calls()+b.Calls()+c.Calls() != 3 || c.Calls() != 0 {
		t.Fatalf("calls %d %d %d: the cap bounds how long a request can take to fail", a.Calls(), b.Calls(), c.Calls())
	}
	if attempts(res) != "a:http_500 a:http_500 b:http_500" {
		t.Fatal(attempts(res))
	}
}

func TestAClientThatLeavesIsNotTheProvidersFault(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	ctx, cancel := context.WithCancel(context.Background())
	a := &fake{name: "a"}
	a.script = []error{context.Canceled}
	b := &fake{name: "b"}
	cancel()
	for i := 0; i < 10; i++ {
		_, res, err := g.chat(ctx, a, b)
		if err == nil || attempts(res) != "a:client_gone" || b.Calls() != 0 {
			t.Fatalf("%v %s", err, attempts(res))
		}
	}
	if g.breaker("a") != Closed {
		t.Fatal("clients that give up must not open a breaker")
	}
}

func TestLeavingDuringTheBackoffEndsTheRequest(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	ctx, cancel := context.WithCancel(context.Background())
	g.r.sleep = func(ctx context.Context, d time.Duration) error {
		cancel()
		return ctx.Err()
	}
	a, b := &fake{name: "a", script: []error{httpErr(500)}}, &fake{name: "b"}
	_, res, err := g.chat(ctx, a, b)
	if !errors.Is(err, context.Canceled) || b.Calls() != 0 || a.Calls() != 1 {
		t.Fatalf("%v, a %d b %d", err, a.Calls(), b.Calls())
	}
	if attempts(res) != "a:http_500 a:client_gone" {
		t.Fatal(attempts(res))
	}
}

func TestRealSleepStopsWhenTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := sleepContext(ctx, time.Hour); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("%v after %s", err, time.Since(start))
	}
	if err := sleepContext(context.Background(), time.Millisecond); err != nil {
		t.Fatal(err)
	}
}

func TestAnUnknownProviderIsAnError(t *testing.T) {
	r := New(defaultPolicy(), []string{"a"})
	_, _, err := r.Chat(context.Background(), nil, []Target{{Provider: &fake{name: "x"}, Name: "x", Model: "m"}})
	if err == nil || !strings.Contains(err.Error(), `no state for provider "x"`) {
		t.Fatalf("%v", err)
	}
}

func TestJudge(t *testing.T) {
	r := New(defaultPolicy(), nil)
	cases := []struct {
		name string
		err  error
		more bool
		act  action
		h    health
		out  string
	}{
		{"500", httpErr(500), true, actRetry, healthFail, "http_500"},
		{"502", httpErr(502), true, actRetry, healthFail, "http_502"},
		{"529", httpErr(529), true, actRetry, healthFail, "http_529"},
		{"408", httpErr(408), true, actRetry, healthFail, "http_408"},
		{"429 and more", httpErr(429), true, actNext, healthIgnore, "http_429"},
		{"429 last", httpErr(429), false, actRetry, healthIgnore, "http_429"},
		{"401", httpErr(401), true, actNext, healthFail, "http_401"},
		{"403", httpErr(403), true, actNext, healthFail, "http_403"},
		{"404", httpErr(404), true, actNext, healthFail, "http_404"},
		{"302", httpErr(302), true, actNext, healthFail, "http_302"},
		{"400", httpErr(400), true, actFatal, healthOK, "http_400"},
		{"409", httpErr(409), true, actFatal, healthOK, "http_409"},
		{"422", httpErr(422), true, actFatal, healthOK, "http_422"},
		{"refused", errRefused, true, actRetry, healthFail, "unreachable"},
		{"timeout", errTimeout, true, actNext, healthFail, "timeout"},
		{"idle", &chat.UpstreamError{Err: chat.ErrStreamIdle}, true, actNext, healthFail, "timeout"},
		{"unsupported", &chat.UnsupportedError{}, true, actNext, healthIgnore, "unsupported"},
		{"wrapped", fmt.Errorf("wrapped: %w", httpErr(503)), true, actRetry, healthFail, "http_503"},
		{"mystery", errors.New("???"), true, actNext, healthFail, "error"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := r.judge(c.err, c.more)
			if v.act != c.act || v.health != c.h || v.outcome != c.out {
				t.Fatalf("got act=%d health=%d outcome=%s, want act=%d health=%d outcome=%s", v.act, v.health, v.outcome, c.act, c.h, c.out)
			}
		})
	}
}

func TestStatus(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	a := &fake{name: "a", script: []error{httpErr(500)}}
	g.chat(context.Background(), a)
	g.chat(context.Background(), a)
	st := g.r.Status()
	if st["a"].State != Open || st["b"].State != Closed || st["a"].OpenFor != 10*time.Second || st["a"].RetryBudget >= 10 || st["b"].RetryBudget != 10 {
		t.Fatalf("%+v", st)
	}
}

func TestCallsCountsOnlyRealCalls(t *testing.T) {
	r := Result{Attempts: []Attempt{{"a", "http_500"}, {"a", "circuit_open"}, {"a", "retry_budget_exhausted"}, {"b", "ok"}}}
	if r.Calls() != 2 {
		t.Fatalf("%d", r.Calls())
	}
	if (Result{}).Calls() != 0 {
		t.Fatal("no attempts, no calls")
	}
}

func TestAttemptString(t *testing.T) {
	if got := (Attempt{"a", "ok"}).String(); got != "a:ok" {
		t.Fatal(got)
	}
}

func TestChatIsSafeUnderConcurrency(t *testing.T) {
	p := defaultPolicy()
	p.BackoffInitial, p.BackoffMax = time.Microsecond, time.Microsecond
	p.Breaker = BreakerConfig{FailureThreshold: 4, OpenFor: time.Millisecond}
	r := New(p, []string{"a", "b"}, WithSleep(func(context.Context, time.Duration) error { return nil }))
	a := &fake{name: "a", script: []error{nil, httpErr(500), nil, httpErr(503), errRefused}}
	b := &fake{name: "b"}
	var served, failed atomic.Int64
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 300; i++ {
				if _, _, err := r.Chat(context.Background(), nil, targets(a, b)); err != nil {
					failed.Add(1)
				} else {
					served.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	if served.Load()+failed.Load() != 2400 || served.Load() == 0 {
		t.Fatalf("served %d, failed %d", served.Load(), failed.Load())
	}
	if failed.Load() != 0 {
		t.Fatalf("b never fails, so no request should: %d failed", failed.Load())
	}
}

// --- streams ---------------------------------------------------------------------------------------------------------

func (g *rig) stream(ctx context.Context, fakes ...*fake) (chat.Stream, Result, error) {
	g.t.Helper()
	return g.r.Stream(ctx, nil, targets(fakes...))
}

func collect(t *testing.T, s chat.Stream) ([]string, error) {
	t.Helper()
	var out []string
	for {
		c, err := s.Recv()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return out, err
		}
		out = append(out, string(c.Data))
	}
}

func TestStreamReplaysTheChunkThatWasReadAhead(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a")
	a := &fake{name: "a"}
	s, res, err := g.stream(context.Background(), a)
	if err != nil || res.Provider != "a" || attempts(res) != "a:ok" {
		t.Fatalf("%v %+v", err, res)
	}
	got, err := collect(t, s)
	if err != nil || strings.Join(got, ",") != "a-1,a-2" {
		t.Fatalf("%v %v: the first chunk must not be lost or doubled", got, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestStreamFailsOverBeforeTheFirstChunk(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	broken := newStream("a", &chat.UpstreamError{Err: errors.New("reset")}, []string{}...)
	broken.chunks = nil
	a := &fake{name: "a", stream: func(int) (chat.Stream, error) { return broken, nil }}
	b := &fake{name: "b"}
	s, res, err := g.stream(context.Background(), a, b)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := collect(t, s)
	if res.Provider != "b" || !res.Fallback || strings.Join(got, ",") != "b-1,b-2" {
		t.Fatalf("%+v %v", res, got)
	}
	if !broken.closed.Load() {
		t.Fatal("the stream that failed at the start must be closed")
	}
	if attempts(res) != "a:unreachable a:unreachable b:ok" {
		t.Fatal(attempts(res))
	}
}

func TestStreamFailsOverWhenStreamingCannotStart(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	a, b := &fake{name: "a", script: []error{httpErr(503)}}, &fake{name: "b"}
	s, res, err := g.stream(context.Background(), a, b)
	if err != nil || res.Provider != "b" {
		t.Fatalf("%v %+v", err, res)
	}
	s.Close()
}

func TestAnEmptyStreamIsAFailure(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	empty := &fakeStream{}
	a := &fake{name: "a", stream: func(int) (chat.Stream, error) { return empty, nil }}
	b := &fake{name: "b"}
	s, res, err := g.stream(context.Background(), a, b)
	if err != nil || res.Provider != "b" || !empty.closed.Load() {
		t.Fatalf("%v %+v", err, res)
	}
	s.Close()
}

func TestStreamDoesNotFailOverAfterTheFirstChunk(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	cut := &chat.UpstreamError{Err: io.ErrUnexpectedEOF}
	a := &fake{name: "a", stream: func(int) (chat.Stream, error) { return newStream("a", cut, "a-1"), nil }}
	b := &fake{name: "b"}
	s, res, err := g.stream(context.Background(), a, b)
	if err != nil || res.Provider != "a" {
		t.Fatalf("%v %+v", err, res)
	}
	got, err := collect(t, s)
	if err != cut || strings.Join(got, ",") != "a-1" {
		t.Fatalf("a break after the first chunk must reach the caller: %v %v", got, err)
	}
	if b.Calls() != 0 {
		t.Fatal("two different answers must never be spliced together")
	}
}

func TestStreamBreaksCountAgainstTheProvider(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a")
	cut := &chat.UpstreamError{Err: io.ErrUnexpectedEOF}
	a := &fake{name: "a", stream: func(int) (chat.Stream, error) { return newStream("a", cut, "a-1"), nil }}
	for i := 0; i < 3; i++ {
		s, _, err := g.stream(context.Background(), a)
		if err != nil {
			t.Fatal(err)
		}
		collect(t, s)
		s.Close()
	}
	if g.breaker("a") != Open {
		t.Fatalf("three streams that broke after starting should open the breaker, it is %s", g.breaker("a"))
	}
}

func TestACleanEndClearsTheCountOfBrokenStreams(t *testing.T) {
	p := defaultPolicy()
	p.Breaker.FailureThreshold = 3
	g := newRig(t, p, "a")
	cut := &chat.UpstreamError{Err: io.ErrUnexpectedEOF}
	broken := func(int) (chat.Stream, error) { return newStream("a", cut, "a-1"), nil }
	healthy := func(int) (chat.Stream, error) { return newStream("a", nil, "a-1"), nil }
	a := &fake{name: "a"}
	run := func(mk func(int) (chat.Stream, error)) {
		a.stream = mk
		s, _, err := g.stream(context.Background(), a)
		if err != nil {
			t.Fatal(err)
		}
		collect(t, s)
		s.Close()
	}
	for i := 0; i < 5; i++ {
		run(broken)
		run(broken)
		run(healthy) // never three broken streams in a row
	}
	if g.breaker("a") != Closed {
		t.Fatalf("streams that were not broken in a row opened the breaker: %s", g.breaker("a"))
	}
}

func TestStreamsThatEndCleanlyDoNotCount(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a")
	a := &fake{name: "a"}
	for i := 0; i < 20; i++ {
		s, _, _ := g.stream(context.Background(), a)
		collect(t, s)
		s.Close()
	}
	if g.breaker("a") != Closed {
		t.Fatal(g.breaker("a"))
	}
}

func TestAClientLeavingMidStreamIsNotABreak(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a")
	ctx, cancel := context.WithCancel(context.Background())
	a := &fake{name: "a", stream: func(int) (chat.Stream, error) {
		return newStream("a", &chat.UpstreamError{Err: context.Canceled}, "a-1"), nil
	}}
	for i := 0; i < 5; i++ {
		s, _, err := g.stream(ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		collect(t, s)
		s.Close()
		ctx, cancel = context.WithCancel(context.Background())
	}
	cancel()
	if g.breaker("a") != Closed {
		t.Fatal("clients that leave must not open a breaker")
	}
}

func TestStreamExhaustion(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a", "b")
	a, b := &fake{name: "a", script: []error{httpErr(500)}}, &fake{name: "b", script: []error{httpErr(502)}}
	s, res, err := g.stream(context.Background(), a, b)
	if s != nil {
		t.Fatal("no stream on failure")
	}
	exhausted(t, err)
	if attempts(res) != "a:http_500 a:http_500 b:http_502 b:http_502" {
		t.Fatal(attempts(res))
	}
}
