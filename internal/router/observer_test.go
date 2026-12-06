package router

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
)

type obsKey struct{}

// recorder is an Observer that writes down what it was told, in order.
type recorder struct {
	mu     sync.Mutex
	events []string
	n      int
}

func (o *recorder) AttemptStart(ctx context.Context, provider, model string) (context.Context, func(string)) {
	o.mu.Lock()
	o.n++
	id := o.n
	o.events = append(o.events, fmt.Sprintf("start#%d %s/%s", id, provider, model))
	o.mu.Unlock()
	return context.WithValue(ctx, obsKey{}, id), func(outcome string) {
		o.mu.Lock()
		o.events = append(o.events, fmt.Sprintf("end#%d %s", id, outcome))
		o.mu.Unlock()
	}
}

func (o *recorder) Skipped(_ context.Context, provider, reason string) {
	o.mu.Lock()
	o.events = append(o.events, "skip "+provider+" "+reason)
	o.mu.Unlock()
}

func (o *recorder) Slow(_ context.Context, provider string) {
	o.mu.Lock()
	o.events = append(o.events, "slow "+provider)
	o.mu.Unlock()
}

func (o *recorder) log() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return strings.Join(o.events, "; ")
}

// seeing is a provider that reports what the context it was called with carries.
type seeing struct {
	fake
	got []any
}

func (s *seeing) Chat(ctx context.Context, r *chat.Request, m string) (*chat.Response, error) {
	s.mu.Lock()
	s.got = append(s.got, ctx.Value(obsKey{}))
	s.mu.Unlock()
	return s.fake.Chat(ctx, r, m)
}

func newObserved(t *testing.T, o Observer) *rig {
	t.Helper()
	g := newRig(t, defaultPolicy(), "a", "b")
	g.r.obs = o
	return g
}

func TestTheObserverSeesEveryTryInOrder(t *testing.T) {
	o := &recorder{}
	g := newObserved(t, o)
	a := &fake{name: "a", script: []error{httpErr(503)}}
	b := &fake{name: "b"}
	if _, _, err := g.chat(context.Background(), a, b); err != nil {
		t.Fatal(err)
	}
	want := "start#1 a/m-a; end#1 http_503; start#2 a/m-a; end#2 http_503; start#3 b/m-b; end#3 ok"
	if got := o.log(); got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
}

func TestEachTryIsCalledWithTheContextTheObserverMade(t *testing.T) {
	g := newObserved(t, &recorder{})
	s := &seeing{fake: fake{name: "a", script: []error{httpErr(503), nil}}}
	_, _, err := g.r.Chat(context.Background(), nil, []Target{{Provider: s, Name: "a", Model: "m"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(s.got) != 2 || s.got[0] != 1 || s.got[1] != 2 {
		t.Fatalf("the provider should have seen the context of attempt 1, then of attempt 2: %v", s.got)
	}
}

func TestSkippedProvidersAreReportedAsSkipped(t *testing.T) {
	o := &recorder{}
	g := newObserved(t, o)
	a := &fake{name: "a", script: []error{httpErr(503)}}
	b := &fake{name: "b"}
	// Three failures open a's breaker (the threshold in defaultPolicy), and then it is skipped.
	for range 2 {
		_, _, _ = g.chat(context.Background(), a, b)
	}
	o.mu.Lock()
	o.events = nil
	o.mu.Unlock()
	if _, _, err := g.chat(context.Background(), a, b); err != nil {
		t.Fatal(err)
	}
	if got, want := o.log(), "skip a circuit_open; start#"; !strings.HasPrefix(got, want) {
		t.Fatalf("got %q, want it to begin with %q", got, want)
	}
}

func TestAClientThatLeavesEndsTheAttemptAsClientGone(t *testing.T) {
	o := &recorder{}
	g := newObserved(t, o)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	a := &fake{name: "a", script: []error{context.Canceled}}
	_, _, _ = g.chat(ctx, a)
	if got := o.log(); !strings.Contains(got, "end#1 client_gone") {
		t.Fatalf("got %q", got)
	}
}

func TestStreamsAreObservedToo(t *testing.T) {
	o := &recorder{}
	g := newObserved(t, o)
	a := &fake{name: "a", script: []error{httpErr(502)}}
	b := &fake{name: "b"}
	st, _, err := g.r.Stream(context.Background(), nil, targets(a, b))
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	if got, want := o.log(), "start#1 a/m-a; end#1 http_502; start#2 a/m-a; end#2 http_502; start#3 b/m-b; end#3 ok"; got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
}

func TestNoObserverIsFine(t *testing.T) {
	g := newRig(t, defaultPolicy(), "a")
	if _, _, err := g.chat(context.Background(), &fake{name: "a"}); err != nil {
		t.Fatal(err)
	}
}
