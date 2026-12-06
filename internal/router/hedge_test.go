package router

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
)

func hedgeTargets(ps ...chat.Provider) []Target {
	out := slowTargets(time.Second, ps...)
	out[0].Hedge = true
	return out
}

// settled waits until a hanging provider has seen its call cancelled.
func settled(t *testing.T, h *hanging) {
	t.Helper()
	eventually(t, h.name+" was cancelled", func() bool { return h.cancelled.Load() == 1 })
}

func TestASlowCallIsHedgedAndTheFirstAnswerWins(t *testing.T) {
	g := newSlowRig(t, 5, "a", "b")
	a, b := newHanging("a"), newHanging("b")
	done := g.chatAsync(hedgeTargets(a, b))
	g.ts.waitFor(t, 1)
	<-a.started
	g.ts.fire()
	<-b.started // the hedge has been called, while a is still waiting
	b.release <- nil

	out := <-done
	if out.err != nil || out.res.Provider != "b" || !out.res.Fallback {
		t.Fatalf("%v answered by %q (fallback %v)", out.err, out.res.Provider, out.res.Fallback)
	}
	if got := attempts(out.res); got != "a:hedge_lost b:ok" {
		t.Fatalf("%s", got)
	}
	settled(t, a) // the slow call was cancelled, not left running
	// a was counted once, for being slow, and its cancellation is not a second failure.
	if g.failures("a") != 1 || g.failures("b") != 0 {
		t.Fatalf("a has %d failures, b has %d", g.failures("a"), g.failures("b"))
	}
	if log := g.obs.log(); !strings.Contains(log, "slow a") || !strings.Contains(log, "end#1 hedge_lost") || !strings.Contains(log, "end#2 ok") {
		t.Fatalf("%s", log)
	}
}

func TestTheSlowCallMayStillAnswerFirst(t *testing.T) {
	g := newSlowRig(t, 5, "a", "b")
	a, b := newHanging("a"), newHanging("b")
	done := g.chatAsync(hedgeTargets(a, b))
	g.ts.waitFor(t, 1)
	g.ts.fire()
	<-b.started
	a.release <- nil // it was only slow

	out := <-done
	if out.err != nil || out.res.Provider != "a" || out.res.Fallback {
		t.Fatalf("%v answered by %q (fallback %v)", out.err, out.res.Provider, out.res.Fallback)
	}
	if got := attempts(out.res); got != "a:ok b:hedge_lost" {
		t.Fatalf("%s", got)
	}
	settled(t, b)
	eventually(t, "b's attempt is ended", func() bool { return strings.Contains(g.obs.log(), "end#2 hedge_lost") })
	// b was cancelled by the gateway, which says nothing about b.
	if g.failures("b") != 0 || g.breaker("b") != Closed {
		t.Fatalf("b has %d failures, %v", g.failures("b"), g.breaker("b"))
	}
}

func TestWhenTheHedgeFailsTooTheChainGoesOnPastIt(t *testing.T) {
	g := newSlowRig(t, 5, "a", "b", "c")
	a, b, c := newHanging("a"), newHanging("b"), &fake{name: "c"}
	done := g.chatAsync(hedgeTargets(a, b, c))
	g.ts.waitFor(t, 1)
	g.ts.fire()
	<-b.started
	b.release <- httpErr(503) // the hedge fails while a is still waiting
	eventually(t, "b is judged", func() bool { return g.failures("b") == 1 })
	a.release <- errTimeout

	out := <-done
	if out.err != nil || out.res.Provider != "c" {
		t.Fatalf("%v answered by %q", out.err, out.res.Provider)
	}
	// b was called once, as the hedge. It is not called again when the loop reaches it.
	if got := attempts(out.res); got != "a:timeout b:http_503 c:ok" {
		t.Fatalf("%s", got)
	}
	if g.failures("b") != 1 {
		t.Fatalf("b was counted %d times, want once", g.failures("b"))
	}
	if len(b.started) != 0 {
		t.Fatal("b was called a second time")
	}
}

func TestAHedgeIsOnlyStartedWhereItCanHelp(t *testing.T) {
	cases := map[string]func(g *slowRig, ts []Target, ps []*hanging) []Target{
		"the target is not marked": func(g *slowRig, ts []Target, ps []*hanging) []Target {
			ts[0].Hedge = false
			return ts
		},
		"the next provider's breaker is open": func(g *slowRig, ts []Target, ps []*hanging) []Target {
			for range 5 {
				g.r.state["b"].breaker.Failure()
			}
			return ts
		},
		"the retry budget is spent": func(g *slowRig, ts []Target, ps []*hanging) []Target {
			for g.r.state["a"].budget.TryRetry() {
			}
			return ts
		},
		"the request has used its attempts": func(g *slowRig, ts []Target, ps []*hanging) []Target {
			g.r.policy.MaxTotalAttempts = 1
			return ts
		},
		"it is the last target": func(g *slowRig, ts []Target, ps []*hanging) []Target { return ts[:1] },
		"the next target is the same provider": func(g *slowRig, ts []Target, ps []*hanging) []Target {
			ts[1] = ts[0]
			ts[1].Hedge = false
			return ts
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			g := newSlowRig(t, 5, "a", "b")
			a, b := newHanging("a"), newHanging("b")
			ts := setup(g, hedgeTargets(a, b), []*hanging{a, b})
			done := g.chatAsync(ts)
			g.ts.waitFor(t, 1)
			g.ts.fire()
			eventually(t, "a is counted as slow", func() bool { return g.failures("a") == 1 })
			if n := len(a.started) + len(b.started); n != 1 {
				t.Fatalf("%d calls have started, want only the slow one: a hedge was started", n)
			}
			// Where the chain goes on to the same provider again (that case has two calls to a), both are released.
			a.release <- errTimeout
			a.release <- errTimeout
			b.release <- nil // where a fails and the chain goes on to b the ordinary way, b answers
			<-done
		})
	}
}

func TestOnceTheBreakerIsOpenHedgingIsAFailoverAndCostsNoBudget(t *testing.T) {
	g := newSlowRig(t, 1, "a", "b") // one slow call opens a's breaker
	for g.r.state["a"].budget.TryRetry() {
	}
	a, b := newHanging("a"), newHanging("b")
	done := g.chatAsync(hedgeTargets(a, b))
	g.ts.waitFor(t, 1)
	g.ts.fire()
	<-b.started // started although a has no retries left to spend
	b.release <- nil
	if out := <-done; out.err != nil || out.res.Provider != "b" {
		t.Fatalf("%v %q", out.err, out.res.Provider)
	}
	if g.breaker("a") != Open {
		t.Fatalf("%v", g.breaker("a"))
	}
}

func TestAHedgeThatCouldNotStartLeavesAHalfOpenBreakerFree(t *testing.T) {
	g := newSlowRig(t, 5, "a", "b") // a stays closed after one slow call, so the hedge has to be paid for
	for range 5 {
		g.r.state["b"].breaker.Failure() // b is open
	}
	g.clock.Advance(11 * time.Second)
	for g.r.state["a"].budget.TryRetry() { // and a has no retries to spend on a hedge
	}
	a, b := newHanging("a"), newHanging("b")
	done := g.chatAsync(hedgeTargets(a, b))
	g.ts.waitFor(t, 1)
	g.ts.fire()
	eventually(t, "a is counted as slow", func() bool { return g.failures("a") == 1 })
	// Asking b's breaker for permission took its test slot. Without a hedge nobody will ever report back, so it must be
	// given back, or b would be shut out until the stale test is replaced.
	eventually(t, "b's test slot is given back", func() bool {
		br := g.r.state["b"].breaker
		br.mu.Lock()
		defer br.mu.Unlock()
		return !br.probing
	})
	a.release <- errTimeout
	b.release <- nil // a failed, so the chain goes on to b the ordinary way, and b answers
	<-done
}

func TestTheClientLeavingEndsBothCalls(t *testing.T) {
	g := newSlowRig(t, 5, "a", "b")
	a, b := newHanging("a"), newHanging("b")
	ctx, cancel := context.WithCancel(context.Background())
	type result struct {
		res Result
		err error
	}
	ch := make(chan result, 1)
	go func() {
		_, res, err := g.r.Chat(ctx, nil, hedgeTargets(a, b))
		ch <- result{res, err}
	}()
	g.ts.waitFor(t, 1)
	g.ts.fire()
	<-b.started
	cancel()
	out := <-ch
	if !errors.Is(out.err, context.Canceled) {
		t.Fatalf("%v", out.err)
	}
	settled(t, a)
	settled(t, b)
	// Neither provider is blamed for the client's leaving, and a was counted once for being slow.
	if g.failures("b") != 0 || g.failures("a") != 1 {
		t.Fatalf("a has %d failures, b has %d", g.failures("a"), g.failures("b"))
	}
	if !strings.Contains(attempts(out.res), "a:client_gone") {
		t.Fatalf("%s", attempts(out.res))
	}
}

// hangingStream is a provider whose Stream call waits to be released, then gives a stream of two chunks.
type hangingStream struct {
	ignoreCancel bool // the call waits for release even after its context is cancelled, like one that was already answering
	name         string
	release      chan struct{}
	started      chan struct{}
	cancelled    atomic.Int32
	mu           sync.Mutex
	opened       []*fakeStream
}

func newHangingStream(name string) *hangingStream {
	return &hangingStream{name: name, release: make(chan struct{}, 4), started: make(chan struct{}, 4)}
}

func (h *hangingStream) Name() string { return h.name }
func (h *hangingStream) Chat(context.Context, *chat.Request, string) (*chat.Response, error) {
	panic("not used")
}
func (h *hangingStream) Stream(ctx context.Context, _ *chat.Request, _ string) (chat.Stream, error) {
	h.started <- struct{}{}
	var done <-chan struct{} = ctx.Done()
	if h.ignoreCancel {
		done = nil
	}
	select {
	case <-h.release:
		s := newStream(h.name, nil)
		h.mu.Lock()
		h.opened = append(h.opened, s)
		h.mu.Unlock()
		return s, nil
	case <-done:
		h.cancelled.Add(1)
		return nil, ctx.Err()
	}
}

func TestAHedgedStreamKeepsReadingAfterTheCallReturns(t *testing.T) {
	g := newSlowRig(t, 5, "a", "b")
	a, b := newHangingStream("a"), newHangingStream("b")
	type result struct {
		st  chat.Stream
		res Result
		err error
	}
	ch := make(chan result, 1)
	go func() {
		st, res, err := g.r.Stream(context.Background(), nil, hedgeTargets(a, b))
		ch <- result{st, res, err}
	}()
	g.ts.waitFor(t, 1)
	<-a.started
	g.ts.fire()
	<-b.started
	b.release <- struct{}{}
	out := <-ch
	if out.err != nil || out.res.Provider != "b" {
		t.Fatalf("%v answered by %q", out.err, out.res.Provider)
	}
	eventually(t, "a was cancelled", func() bool { return a.cancelled.Load() == 1 })

	// The winner's stream must still work: its context was not cancelled with the loser's.
	var got []string
	for {
		c, err := out.st.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("reading the winner's stream: %v", err)
		}
		got = append(got, string(c.Data))
	}
	if strings.Join(got, " ") != "b-1 b-2" {
		t.Fatalf("%v", got)
	}
	_ = out.st.Close()
}

func (h *hangingStream) closedCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, s := range h.opened {
		if s.closed.Load() {
			n++
		}
	}
	return n
}

func streamHedge(g *slowRig, a, b chat.Provider) <-chan error {
	ch := make(chan error, 1)
	go func() {
		_, _, err := g.r.Stream(context.Background(), nil, hedgeTargets(a, b))
		ch <- err
	}()
	return ch
}

func TestAStreamTheHedgeOpensAfterItLostIsClosed(t *testing.T) {
	g := newSlowRig(t, 5, "a", "b")
	a, b := newHangingStream("a"), newHangingStream("b")
	b.ignoreCancel = true
	ch := streamHedge(g, a, b)
	g.ts.waitFor(t, 1)
	<-a.started
	g.ts.fire()
	<-b.started
	a.release <- struct{}{} // the slow call answers, and the request is served from it
	if err := <-ch; err != nil {
		t.Fatal(err)
	}
	b.release <- struct{}{} // the cancelled hedge opens a stream anyway, which nobody will read
	eventually(t, "the hedge's stream is closed", func() bool { return b.closedCount() == 1 })
	if a.closedCount() != 0 {
		t.Fatal("the stream that is being served was closed")
	}
}

func TestAStreamTheSlowCallOpensAfterItLostIsClosed(t *testing.T) {
	g := newSlowRig(t, 5, "a", "b")
	a, b := newHangingStream("a"), newHangingStream("b")
	a.ignoreCancel = true
	ch := streamHedge(g, a, b)
	g.ts.waitFor(t, 1)
	<-a.started
	g.ts.fire()
	<-b.started
	b.release <- struct{}{} // the hedge answers
	if err := <-ch; err != nil {
		t.Fatal(err)
	}
	a.release <- struct{}{}
	eventually(t, "the slow call's stream is closed", func() bool { return a.closedCount() == 1 })
	if b.closedCount() != 0 {
		t.Fatal("the stream that is being served was closed")
	}
}

func TestTheHedgesAttemptCountsAgainstTheRequestsLimit(t *testing.T) {
	g := newSlowRig(t, 5, "a", "b", "c")
	g.r.policy.MaxTotalAttempts = 2
	a, b, c := newHanging("a"), newHanging("b"), &fake{name: "c"}
	done := g.chatAsync(hedgeTargets(a, b, c))
	g.ts.waitFor(t, 1)
	g.ts.fire()
	<-b.started
	b.release <- httpErr(503)
	a.release <- errTimeout
	out := <-done
	// Two attempts were made (a and its hedge b), which is all the request may use, so c is not tried.
	var ex *ExhaustedError
	if !errors.As(out.err, &ex) || c.Calls() != 0 {
		t.Fatalf("%v, c was called %d times", out.err, c.Calls())
	}
}

// halfOpen makes the breaker of a provider half-open, so that the next Allow takes its one test slot.
func (g *slowRig) halfOpen(name string) {
	g.r.state[name].breaker.Failure()
	g.clock.Advance(11 * time.Second)
}

func TestAHedgeThatAnswersClosesAHalfOpenBreaker(t *testing.T) {
	g := newSlowRig(t, 1, "a", "b")
	g.halfOpen("b")
	a, b := newHanging("a"), newHanging("b")
	done := g.chatAsync(hedgeTargets(a, b))
	g.ts.waitFor(t, 1)
	g.ts.fire()
	<-b.started
	b.release <- nil
	if out := <-done; out.err != nil || out.res.Provider != "b" {
		t.Fatalf("%v %q", out.err, out.res.Provider)
	}
	if g.breaker("b") != Closed {
		t.Fatalf("b answered its test call, and its breaker is %v", g.breaker("b"))
	}
}

func TestAHedgeThatLostGivesBackTheTestSlot(t *testing.T) {
	g := newSlowRig(t, 1, "a", "b")
	g.halfOpen("b")
	a, b := newHanging("a"), newHanging("b")
	done := g.chatAsync(hedgeTargets(a, b))
	g.ts.waitFor(t, 1)
	g.ts.fire()
	<-b.started
	a.release <- nil // the slow call answers first
	<-done
	settled(t, b)
	// b's breaker is still half-open, and b was cancelled without an answer, so the slot must be free for the next test.
	eventually(t, "b's test slot is free", func() bool {
		b := g.r.state["b"].breaker
		b.mu.Lock()
		defer b.mu.Unlock()
		return !b.probing
	})
}

func TestAHedgeCancelledByTheClientGivesBackTheTestSlot(t *testing.T) {
	g := newSlowRig(t, 1, "a", "b")
	g.halfOpen("b")
	a, b := newHanging("a"), newHanging("b")
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan error, 1)
	go func() { _, _, err := g.r.Chat(ctx, nil, hedgeTargets(a, b)); ch <- err }()
	g.ts.waitFor(t, 1)
	g.ts.fire()
	<-b.started
	cancel()
	<-ch
	br := g.r.state["b"].breaker
	br.mu.Lock()
	probing := br.probing
	br.mu.Unlock()
	if probing {
		t.Fatal("b's test slot is still taken by a call the client abandoned")
	}
}
