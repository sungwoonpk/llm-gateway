package router

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
)

// Target is one provider, and the model name that provider knows, in the chain of a model alias.
type Target struct {
	Provider chat.Provider
	Name     string
	Model    string
	// SlowAfter, when above zero, is how long a call may wait for its answer before the circuit breaker counts it as a
	// failure. The call is not cancelled. See Router.attemptWithSlowCheck.
	SlowAfter time.Duration
}

// Policy is how hard the router tries.
type Policy struct {
	// MaxAttemptsPerTarget counts the first try: 2 means one retry on the same provider before moving on.
	MaxAttemptsPerTarget int
	// MaxTotalAttempts caps the tries of one request across the whole chain, which bounds how long a request can take
	// to fail.
	MaxTotalAttempts int
	// BackoffInitial and BackoffMax bound the wait before a retry. The wait is a random share of an exponentially
	// growing ceiling, so that clients that failed together do not retry together.
	BackoffInitial time.Duration
	BackoffMax     time.Duration
	Breaker        BreakerConfig
	RetryBudget    BudgetConfig
}

// Attempt is the record of one try, kept for the access log.
type Attempt struct {
	Provider string
	Outcome  string
}

func (a Attempt) String() string { return a.Provider + ":" + a.Outcome }

// skipped is true for entries that record a decision not to call, rather than a call.
func (a Attempt) skipped() bool {
	return a.Outcome == "circuit_open" || a.Outcome == "retry_budget_exhausted"
}

// Result describes how a request was served, or how it failed.
type Result struct {
	// Provider and Model are those of the target that answered. Empty when nothing did.
	Provider string
	Model    string
	// Fallback is true when a provider other than the first in the chain answered.
	Fallback bool
	Attempts []Attempt
}

// Calls is how many times a provider was actually called. Attempts also holds the providers that were skipped.
func (r Result) Calls() int {
	n := 0
	for _, a := range r.Attempts {
		if !a.skipped() {
			n++
		}
	}
	return n
}

// AttemptLog lists the attempts as "provider:outcome" strings.
func (r Result) AttemptLog() []string {
	out := make([]string, len(r.Attempts))
	for i, a := range r.Attempts {
		out[i] = a.String()
	}
	return out
}

// ExhaustedError means every provider in the chain was tried or skipped and none answered.
type ExhaustedError struct {
	Attempts []Attempt
	// Last is the last real failure: the error of the last call that was actually made and failed for a reason that is
	// not "this provider cannot express the request". Nil when no such call was made.
	Last error
	// RetryAfter is how long until the earliest open circuit breaker lets a test request through. Zero if none is open.
	RetryAfter time.Duration

	unsupported *chat.UnsupportedError
	circuitOpen bool
}

func (e *ExhaustedError) Error() string {
	var parts []string
	for _, a := range e.Attempts {
		parts = append(parts, a.String())
	}
	switch {
	case e.Last != nil:
		return fmt.Sprintf("every provider failed (%s): %v", strings.Join(parts, ", "), e.Last)
	case e.Unsupported() != nil:
		return e.unsupported.Error()
	}
	return fmt.Sprintf("every provider is unavailable (%s)", strings.Join(parts, ", "))
}

func (e *ExhaustedError) Unwrap() error { return e.Last }

// Unsupported returns the reason when the request could not be served only because no provider in the chain can express
// it, and nil when a provider was down or failing, which is the more useful thing to tell the client.
func (e *ExhaustedError) Unsupported() *chat.UnsupportedError {
	if e.Last == nil && !e.circuitOpen {
		return e.unsupported
	}
	return nil
}

type providerState struct {
	breaker *Breaker
	budget  *Budget
}

// Router walks the chain of targets of a request. It keeps one circuit breaker and one retry budget per provider, shared
// by every request, because a provider's health is a fact about the provider and not about one request.
type Router struct {
	policy Policy
	state  map[string]*providerState
	sleep  func(context.Context, time.Duration) error
	rand   func() float64
	obs    Observer
	after  func(d time.Duration, f func()) (stop func() bool)
}

// Observer is told about every try of a provider, so that it can time it, count it and trace it. It is how a trace gets
// one span per attempt, and how the traceparent header reaches the provider: the context AttemptStart returns is the one
// the call is made with.
type Observer interface {
	// AttemptStart is called just before a provider is called. The returned function is called once, with the outcome
	// recorded in the access log ("ok", "http_503", "timeout", "client_gone" and so on), when the call is over. For a
	// stream the call is over when its first chunk has arrived or it has failed.
	AttemptStart(ctx context.Context, provider, model string) (context.Context, func(outcome string))
	// Skipped is called when a provider was not called: "circuit_open" or "retry_budget_exhausted".
	Skipped(ctx context.Context, provider, reason string)
	// Slow is called when a call has waited longer than the provider's slow_after and was counted against its breaker.
	// The call is still running, and AttemptStart's function will be called for it as usual.
	Slow(ctx context.Context, provider string)
}

// Option changes how a Router behaves, for tests and for observing it.
type Option func(*config)

type config struct {
	now      func() time.Time
	sleep    func(context.Context, time.Duration) error
	rand     func() float64
	onChange func(provider string, from, to State)
	observer Observer
	afterFn  func(d time.Duration, f func()) (stop func() bool)
}

// WithAfterFunc replaces the timer behind the slow-call check: it must run f once, after d, unless stop is called
// first, and stop must report whether it prevented that.
func WithAfterFunc(f func(d time.Duration, fn func()) (stop func() bool)) Option {
	return func(c *config) { c.afterFn = f }
}

// WithObserver registers an Observer.
func WithObserver(o Observer) Option { return func(c *config) { c.observer = o } }

// WithClock replaces the clock the circuit breakers read.
func WithClock(now func() time.Time) Option { return func(c *config) { c.now = now } }

// WithSleep replaces the wait between retries.
func WithSleep(f func(context.Context, time.Duration) error) Option {
	return func(c *config) { c.sleep = f }
}

// WithRand replaces the source of jitter. It must return values in [0, 1).
func WithRand(f func() float64) Option { return func(c *config) { c.rand = f } }

// OnBreakerChange registers a function called whenever a provider's circuit breaker changes state.
func OnBreakerChange(f func(provider string, from, to State)) Option {
	return func(c *config) { c.onChange = f }
}

// New builds a router for the named providers.
func New(policy Policy, providers []string, opts ...Option) *Router {
	c := &config{now: time.Now, sleep: sleepContext, rand: rand.Float64, // #nosec G404 -- jitter, not security
		afterFn: func(d time.Duration, f func()) func() bool { return time.AfterFunc(d, f).Stop }}
	for _, o := range opts {
		o(c)
	}
	r := &Router{policy: policy, state: make(map[string]*providerState, len(providers)), sleep: c.sleep, rand: c.rand, obs: c.observer, after: c.afterFn}
	for _, name := range providers {
		var onChange func(from, to State)
		if c.onChange != nil {
			name := name
			onChange = func(from, to State) { c.onChange(name, from, to) }
		}
		r.state[name] = &providerState{
			breaker: NewBreaker(policy.Breaker, c.now, onChange),
			budget:  NewBudget(policy.RetryBudget),
		}
	}
	return r
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ProviderStatus is the router's view of one provider.
type ProviderStatus struct {
	Name        string
	State       State
	RetryBudget float64
	OpenFor     time.Duration
}

// Status reports every provider's breaker state and retry allowance, by provider name.
func (r *Router) Status() map[string]ProviderStatus {
	out := make(map[string]ProviderStatus, len(r.state))
	for name, st := range r.state {
		out[name] = ProviderStatus{Name: name, State: st.breaker.State(), RetryBudget: st.budget.Tokens(), OpenFor: st.breaker.RetryAfter()}
	}
	return out
}

// Chat serves a non-streamed request from the first target that can.
func (r *Router) Chat(ctx context.Context, req *chat.Request, targets []Target) (*chat.Response, Result, error) {
	var resp *chat.Response
	res, err := r.run(ctx, targets, (*Breaker).Success, func(ctx context.Context, t Target) error {
		var err error
		resp, err = t.Provider.Chat(ctx, req, t.Model)
		return err
	})
	if err != nil {
		return nil, res, err
	}
	return resp, res, nil
}

// Stream serves a streamed request. A target counts as answering only once its first chunk has arrived, because until
// then nothing has been shown to the client and another provider can still take over without anyone noticing. After
// the first chunk the provider is committed to: switching then would splice two different answers together, so a
// failure later in the stream is passed on, and recorded against the provider's circuit breaker.
func (r *Router) Stream(ctx context.Context, req *chat.Request, targets []Target) (chat.Stream, Result, error) {
	var out chat.Stream
	res, err := r.run(ctx, targets, (*Breaker).Started, func(actx context.Context, t Target) error {
		st, err := t.Provider.Stream(actx, req, t.Model)
		if err != nil {
			return err
		}
		first, err := st.Recv()
		if errors.Is(err, io.EOF) {
			err = &chat.UpstreamError{Provider: t.Name, Err: errors.New("the stream ended without a single chunk")}
		}
		if err != nil {
			_ = st.Close()
			return err
		}
		// Once the answer is under way, how it ends tells the breaker whether the provider is any good: a clean end is a
		// success, a break is a failure, and a client that leaves is neither.
		b := r.state[t.Name].breaker
		out = &primedStream{inner: st, first: first, havefirst: true, ctx: ctx, onBreak: b.Failure, onDone: b.Success}
		return nil
	})
	if err != nil {
		return nil, res, err
	}
	return out, res, nil
}

// primedStream replays a chunk that was read ahead, then continues with the stream it came from.
type primedStream struct {
	inner     chat.Stream
	first     chat.Chunk
	havefirst bool
	onBreak   func()
	onDone    func()
	ctx       context.Context
}

func (p *primedStream) Recv() (chat.Chunk, error) {
	if p.havefirst {
		p.havefirst = false
		return p.first, nil
	}
	c, err := p.inner.Recv()
	switch {
	case err == nil:
	case errors.Is(err, io.EOF):
		if p.onDone != nil {
			p.onDone()
			p.onDone, p.onBreak = nil, nil
		}
	case p.onBreak != nil && p.ctx.Err() == nil:
		p.onBreak()
		p.onDone, p.onBreak = nil, nil
	}
	return c, err
}

func (p *primedStream) Close() error { return p.inner.Close() }

type action int

const (
	actRetry action = iota // try the same provider again after a wait
	actNext                // give up on this provider for this request and try the next
	actFatal               // the request itself is wrong: no other provider will say otherwise
)

type health int

const (
	healthOK health = iota
	healthFail
	healthIgnore
)

type verdict struct {
	act     action
	health  health
	outcome string
	delay   time.Duration // a wait the provider asked for, if any
}

// judge decides what an error means. moreTargets says whether another provider is waiting, which changes what a
// rate-limited answer is worth: with somewhere else to go there is no reason to wait, without it a short wait may help.
func (r *Router) judge(err error, moreTargets bool) verdict {
	var un *chat.UnsupportedError
	if errors.As(err, &un) {
		return verdict{act: actNext, health: healthIgnore, outcome: "unsupported"}
	}
	var ue *chat.UpstreamError
	if !errors.As(err, &ue) {
		return verdict{act: actNext, health: healthFail, outcome: "error"}
	}
	switch {
	case ue.Status == 0:
		if chat.IsTimeout(err) {
			// A timeout has already cost a whole timeout. Asking the same provider again would double that.
			return verdict{act: actNext, health: healthFail, outcome: "timeout"}
		}
		return verdict{act: actRetry, health: healthFail, outcome: "unreachable"}
	case ue.Status == http.StatusTooManyRequests:
		v := verdict{act: actRetry, health: healthIgnore, outcome: "http_429", delay: ue.RetryAfter}
		// A provider that rate limits is busy, not broken. Move on if there is somewhere to go, and wait only if the
		// wait it asks for is short.
		if moreTargets || ue.RetryAfter > r.policy.BackoffMax {
			v.act = actNext
		}
		return v
	case ue.Status == http.StatusRequestTimeout || ue.Status >= 500:
		v := verdict{act: actRetry, health: healthFail, outcome: fmt.Sprintf("http_%d", ue.Status), delay: ue.RetryAfter}
		if ue.RetryAfter > r.policy.BackoffMax {
			v.act = actNext
		}
		return v
	case ue.Status == http.StatusUnauthorized || ue.Status == http.StatusForbidden || ue.Status == http.StatusNotFound || (ue.Status >= 300 && ue.Status < 400):
		// The provider is refusing the gateway, not this request: a wrong key, a model that is not there. Asking again
		// changes nothing, but another provider may be fine.
		return verdict{act: actNext, health: healthFail, outcome: fmt.Sprintf("http_%d", ue.Status)}
	}
	// Any other 4xx: the provider understood and said the request is wrong. Another provider would say the same, and
	// the provider is healthy.
	return verdict{act: actFatal, health: healthOK, outcome: fmt.Sprintf("http_%d", ue.Status)}
}

// backoff is full jitter: a random wait up to an exponentially growing ceiling.
func (r *Router) backoff(retry int) time.Duration {
	ceiling := r.policy.BackoffInitial
	for i := 0; i < retry && ceiling < r.policy.BackoffMax; i++ {
		ceiling *= 2
	}
	if ceiling > r.policy.BackoffMax {
		ceiling = r.policy.BackoffMax
	}
	return time.Duration(r.rand() * float64(ceiling))
}

// run is the policy, shared by Chat and Stream. attempt makes one call to a target, and onSuccess is what the
// breaker is told when it works: for a plain call that is a success, for a stream only that it has started.
func (r *Router) run(ctx context.Context, targets []Target, onSuccess func(*Breaker), attempt func(context.Context, Target) error) (Result, error) {
	var res Result
	ex := &ExhaustedError{}
	total := 0

	for i, t := range targets {
		st, ok := r.state[t.Name]
		if !ok {
			return res, fmt.Errorf("router: no state for provider %q", t.Name)
		}
		deposited := false
		for try := 0; try < r.policy.MaxAttemptsPerTarget; try++ {
			if total >= r.policy.MaxTotalAttempts {
				return r.exhausted(res, ex, targets), ex
			}
			if !st.breaker.Allow() {
				res.Attempts = append(res.Attempts, Attempt{t.Name, "circuit_open"})
				r.skipped(ctx, t.Name, "circuit_open")
				ex.circuitOpen = true
				break
			}
			if !deposited {
				st.budget.Deposit()
				deposited = true
			}
			total++

			actx, end := r.attemptStart(ctx, t)
			slow, err := r.attemptWithSlowCheck(actx, t, st.breaker, attempt)
			if err == nil {
				onSuccess(st.breaker)
				end("ok")
				res.Attempts = append(res.Attempts, Attempt{t.Name, "ok"})
				res.Provider, res.Model, res.Fallback = t.Name, t.Model, i > 0
				return res, nil
			}
			if ctx.Err() != nil {
				// The client left, or its own deadline passed. That is nothing the provider did.
				st.breaker.Ignore()
				end("client_gone")
				res.Attempts = append(res.Attempts, Attempt{t.Name, "client_gone"})
				return res, err
			}

			v := r.judge(err, i < len(targets)-1)
			switch v.health {
			case healthOK:
				st.breaker.Success()
			case healthFail:
				// A call that was already counted as a failure for being slow is not counted twice for how it ended.
				if !slow {
					st.breaker.Failure()
				}
			default:
				st.breaker.Ignore()
			}
			end(v.outcome)
			res.Attempts = append(res.Attempts, Attempt{t.Name, v.outcome})

			var un *chat.UnsupportedError
			if errors.As(err, &un) {
				if ex.unsupported == nil {
					ex.unsupported = un
				}
			} else {
				ex.Last = err
			}

			if v.act == actFatal {
				return res, err
			}
			if v.act == actNext || try+1 >= r.policy.MaxAttemptsPerTarget {
				break
			}
			if st.breaker.State() == Open {
				// This very failure was the one that opened it. There is no point in waiting to find out.
				res.Attempts = append(res.Attempts, Attempt{t.Name, "circuit_open"})
				r.skipped(ctx, t.Name, "circuit_open")
				ex.circuitOpen = true
				break
			}
			if !st.budget.TryRetry() {
				res.Attempts = append(res.Attempts, Attempt{t.Name, "retry_budget_exhausted"})
				r.skipped(ctx, t.Name, "retry_budget_exhausted")
				break
			}
			wait := r.backoff(try)
			if v.delay > wait {
				wait = v.delay
			}
			if err := r.sleep(ctx, wait); err != nil {
				res.Attempts = append(res.Attempts, Attempt{t.Name, "client_gone"})
				return res, err
			}
		}
	}
	return r.exhausted(res, ex, targets), ex
}

// attemptWithSlowCheck makes the call, and if the target has a slow_after and the call is still waiting for its answer
// when that time has passed, counts it once as a failure against the provider's circuit breaker, without cancelling it.
// That is what lets a provider that hangs be given up on after slow_after instead of after the whole timeout: the
// breaker opens when enough calls have been waiting that long, and later requests skip the provider at once. The
// requests already waiting still wait for their own timeout. It reports whether the call was counted, so that the
// caller does not count its end a second time.
func (r *Router) attemptWithSlowCheck(ctx context.Context, t Target, b *Breaker, attempt func(context.Context, Target) error) (slow bool, err error) {
	if t.SlowAfter <= 0 {
		return false, attempt(ctx, t)
	}
	var mu sync.Mutex
	finished, fired := false, false
	stop := r.after(t.SlowAfter, func() {
		mu.Lock()
		if finished {
			mu.Unlock()
			return
		}
		fired = true
		// Still under the lock, so that the end of the call cannot be judged between the decision to count it and the
		// count: a half-open breaker that has just been closed by a late success must not be reopened by this.
		b.Failure()
		mu.Unlock()
		if r.obs != nil {
			r.obs.Slow(ctx, t.Name)
		}
	})
	err = attempt(ctx, t)
	stop()
	mu.Lock()
	finished = true
	slow = fired
	mu.Unlock()
	return slow, err
}

// attemptStart tells the observer, if there is one, that a provider is about to be called.
func (r *Router) attemptStart(ctx context.Context, t Target) (context.Context, func(string)) {
	if r.obs == nil {
		return ctx, func(string) {}
	}
	return r.obs.AttemptStart(ctx, t.Name, t.Model)
}

func (r *Router) skipped(ctx context.Context, provider, reason string) {
	if r.obs != nil {
		r.obs.Skipped(ctx, provider, reason)
	}
}

func (r *Router) exhausted(res Result, ex *ExhaustedError, targets []Target) Result {
	ex.Attempts = res.Attempts
	for _, t := range targets {
		if st, ok := r.state[t.Name]; ok {
			if d := st.breaker.RetryAfter(); d > 0 && (ex.RetryAfter == 0 || d < ex.RetryAfter) {
				ex.RetryAfter = d
			}
		}
	}
	return res
}
