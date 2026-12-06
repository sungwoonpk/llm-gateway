package router

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
)

// timers stands in for the clock behind the slow-call check: nothing fires until the test says so.
type timers struct {
	mu   sync.Mutex
	list []*timer
}

type timer struct {
	d       time.Duration
	fn      func()
	stopped bool
}

func (ts *timers) after(d time.Duration, fn func()) func() bool {
	t := &timer{d: d, fn: fn}
	ts.mu.Lock()
	ts.list = append(ts.list, t)
	ts.mu.Unlock()
	return func() bool {
		ts.mu.Lock()
		defer ts.mu.Unlock()
		was := !t.stopped
		t.stopped = true
		return was
	}
}

func (ts *timers) count() int {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return len(ts.list)
}

// waitFor blocks until n timers have been set, which is how a test knows a call is under way.
func (ts *timers) waitFor(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < 1000 && ts.count() < n; i++ {
		time.Sleep(time.Millisecond)
	}
	if ts.count() < n {
		t.Fatalf("only %d timers were set, want %d", ts.count(), n)
	}
}

// eventually waits for something the router does in its own goroutine after a timer fired.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 2000; i++ {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("never happened: %s", what)
}

// fire runs the callbacks of every timer that has not been stopped.
func (ts *timers) fire() {
	ts.mu.Lock()
	var fns []func()
	for _, t := range ts.list {
		if !t.stopped {
			t.stopped = true
			fns = append(fns, t.fn)
		}
	}
	ts.mu.Unlock()
	for _, f := range fns {
		f()
	}
}

// hanging is a provider whose calls wait until the test lets them end with the error (or success, when nil) it sends.
type hanging struct {
	name      string
	release   chan error
	started   chan struct{}
	cancelled atomic.Int32 // calls that ended because their context was cancelled
}

func newHanging(name string) *hanging {
	return &hanging{name: name, release: make(chan error, 16), started: make(chan struct{}, 16)}
}

func (h *hanging) Name() string { return h.name }
func (h *hanging) Chat(ctx context.Context, _ *chat.Request, _ string) (*chat.Response, error) {
	h.started <- struct{}{}
	select {
	case err := <-h.release:
		if err != nil {
			return nil, err
		}
		return &chat.Response{Body: []byte(`{"from":"` + h.name + `"}`)}, nil
	case <-ctx.Done():
		h.cancelled.Add(1)
		return nil, ctx.Err()
	}
}
func (h *hanging) Stream(context.Context, *chat.Request, string) (chat.Stream, error) {
	panic("not used")
}

type slowRig struct {
	*rig
	ts  *timers
	obs *recorder
}

func newSlowRig(t *testing.T, threshold int, providers ...string) *slowRig {
	t.Helper()
	p := defaultPolicy()
	p.Breaker.FailureThreshold = threshold
	g := &slowRig{rig: newRig(t, p, providers...), ts: &timers{}, obs: &recorder{}}
	g.r.after = g.ts.after
	g.r.obs = g.obs
	return g
}

func slowTargets(slowAfter time.Duration, ps ...chat.Provider) []Target {
	var out []Target
	for _, p := range ps {
		out = append(out, Target{Provider: p, Name: p.Name(), Model: "m-" + p.Name(), SlowAfter: slowAfter})
	}
	return out
}

func (g *slowRig) failures(name string) int {
	b := g.r.state[name].breaker
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.failures
}

type outcome struct {
	res Result
	err error
}

func (g *slowRig) chatAsync(ts []Target) <-chan outcome {
	ch := make(chan outcome, 1)
	go func() {
		_, res, err := g.r.Chat(context.Background(), nil, ts)
		ch <- outcome{res, err}
	}()
	return ch
}

func TestASlowCallIsCountedOnceAndNotCancelled(t *testing.T) {
	g := newSlowRig(t, 2, "a")
	a := newHanging("a")
	done := g.chatAsync(slowTargets(2*time.Second, a))
	g.ts.waitFor(t, 1)
	if g.ts.list[0].d != 2*time.Second {
		t.Fatalf("the timer is set for %v, want slow_after", g.ts.list[0].d)
	}

	g.ts.fire()
	eventually(t, "the slow call is counted", func() bool { return g.failures("a") == 1 })
	if g.failures("a") != 1 || g.breaker("a") != Closed {
		t.Fatalf("one slow call is one failure: %d failures, %v", g.failures("a"), g.breaker("a"))
	}
	eventually(t, "the observer is told", func() bool { return strings.Contains(g.obs.log(), "slow a") })
	if !strings.Contains(g.obs.log(), "slow a") {
		t.Fatalf("the observer was not told: %s", g.obs.log())
	}
	select {
	case <-done:
		t.Fatal("the slow call must not be cancelled")
	default:
	}

	a.release <- errTimeout // it ends the way a hung call does, after the whole timeout
	out := <-done
	if out.err == nil {
		t.Fatal("expected the call to fail")
	}
	if g.failures("a") != 1 {
		t.Fatalf("its end was counted again: %d failures, want 1", g.failures("a"))
	}
}

func TestEnoughSlowCallsOpenTheBreakerWhileTheyAreStillWaiting(t *testing.T) {
	g := newSlowRig(t, 3, "a", "b")
	a, b := newHanging("a"), &fake{name: "b"}
	var waiting []<-chan outcome
	for range 3 {
		waiting = append(waiting, g.chatAsync(slowTargets(time.Second, a, b)))
	}
	g.ts.waitFor(t, 3)
	g.ts.fire()
	eventually(t, "the breaker opens", func() bool { return g.breaker("a") == Open })
	if g.breaker("a") != Open {
		t.Fatalf("three calls have waited too long and the breaker is %v", g.breaker("a"))
	}

	// A request that arrives now does not wait at all: a is skipped and b answers.
	_, res, err := g.r.Chat(context.Background(), nil, slowTargets(time.Second, a, b))
	if err != nil || attempts(res) != "a:circuit_open b:ok" {
		t.Fatalf("%s, %v", attempts(res), err)
	}

	// The ones that were already waiting still wait for their own timeout, and then fail over.
	for range 3 {
		a.release <- errTimeout
	}
	for _, w := range waiting {
		out := <-w
		if out.err != nil || out.res.Provider != "b" {
			t.Fatalf("%v answered by %q", out.err, out.res.Provider)
		}
	}
}

func TestACallThatEndsInTimeIsNeverCounted(t *testing.T) {
	g := newSlowRig(t, 1, "a")
	a := newHanging("a")
	done := g.chatAsync(slowTargets(time.Second, a))
	g.ts.waitFor(t, 1)
	a.release <- nil
	if out := <-done; out.err != nil {
		t.Fatal(out.err)
	}
	// The timer was stopped when the call ended, and even a callback that runs late must do nothing.
	g.ts.mu.Lock()
	fn, stopped := g.ts.list[0].fn, g.ts.list[0].stopped
	g.ts.mu.Unlock()
	if !stopped {
		t.Fatal("the timer was left running after the call ended")
	}
	fn()
	if g.failures("a") != 0 || g.breaker("a") != Closed || strings.Contains(g.obs.log(), "slow") {
		t.Fatalf("%d failures, %v, %s", g.failures("a"), g.breaker("a"), g.obs.log())
	}
}

func TestASlowCallThatThenAnswersClearsTheCount(t *testing.T) {
	g := newSlowRig(t, 3, "a")
	a := newHanging("a")
	done := g.chatAsync(slowTargets(time.Second, a))
	g.ts.waitFor(t, 1)
	g.ts.fire()
	eventually(t, "the slow call is counted", func() bool { return g.failures("a") == 1 })
	a.release <- nil
	if out := <-done; out.err != nil || out.res.Provider != "a" {
		t.Fatalf("a slow answer is still an answer: %v %q", out.err, out.res.Provider)
	}
	if g.failures("a") != 0 {
		t.Fatalf("the provider did answer, so the count is cleared: %d", g.failures("a"))
	}
}

func TestASlowTestCallReopensAHalfOpenBreakerAtOnce(t *testing.T) {
	g := newSlowRig(t, 1, "a")
	g.r.state["a"].breaker.Failure() // opens it
	g.clock.Advance(11 * time.Second)

	a := newHanging("a")
	done := g.chatAsync(slowTargets(time.Second, a))
	g.ts.waitFor(t, 1)
	if g.breaker("a") != HalfOpen {
		t.Fatalf("%v, want the test call to be under way", g.breaker("a"))
	}
	g.ts.fire()
	eventually(t, "the breaker reopens", func() bool { return g.breaker("a") == Open })
	if g.breaker("a") != Open {
		t.Fatalf("a test call that hangs must reopen the breaker without waiting for its timeout: %v", g.breaker("a"))
	}
	a.release <- errTimeout
	<-done
	if g.breaker("a") != Open {
		t.Fatalf("%v", g.breaker("a"))
	}
}

func TestWithoutSlowAfterNoTimerIsSet(t *testing.T) {
	g := newSlowRig(t, 3, "a")
	a := &fake{name: "a"}
	if _, _, err := g.r.Chat(context.Background(), nil, slowTargets(0, a)); err != nil {
		t.Fatal(err)
	}
	if g.ts.count() != 0 {
		t.Fatalf("%d timers were set for a provider with no slow_after", g.ts.count())
	}
}
