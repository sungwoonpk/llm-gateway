package gateway

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
	"github.com/sungwoonpk/llm-gateway/internal/metrics"
	"github.com/sungwoonpk/llm-gateway/internal/mock"
	"github.com/sungwoonpk/llm-gateway/internal/provider"
	"github.com/sungwoonpk/llm-gateway/internal/router"
)

// observed is a gateway with metrics and an in-memory span recorder.
type observed struct {
	*limitedGateway
	spans   *tracetest.SpanRecorder
	metrics *metrics.Metrics
}

func newObserved(t *testing.T, teamLimits string, faults mock.Faults) *observed {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	m := metrics.New()
	g := newLimited(t, teamLimits, nil, faults, nil, func(gw *Gateway) { gw.SetTelemetry(m, tp) })
	return &observed{limitedGateway: g, spans: rec, metrics: m}
}

func (o *observed) scrape() string {
	rec := httptest.NewRecorder()
	o.metrics.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	b, _ := io.ReadAll(rec.Body)
	return string(b)
}

func (o *observed) span(t *testing.T, name string) sdktrace.ReadOnlySpan {
	t.Helper()
	var found []sdktrace.ReadOnlySpan
	for _, s := range o.spans.Ended() {
		if s.Name() == name {
			found = append(found, s)
		}
	}
	if len(found) != 1 {
		var names []string
		for _, s := range o.spans.Ended() {
			names = append(names, s.Name())
		}
		t.Fatalf("%d spans named %q among %v", len(found), name, names)
	}
	return found[0]
}

func attrs(s sdktrace.ReadOnlySpan) map[string]attribute.Value {
	m := map[string]attribute.Value{}
	for _, kv := range s.Attributes() {
		m[string(kv.Key)] = kv.Value
	}
	return m
}

const chatSpan = "POST /v1/chat/completions"

func TestARequestIsOneTraceWithASpanForEachStep(t *testing.T) {
	o := newObserved(t, `{"requests_per_minute": 100}`, mock.Faults{})
	resp := o.chat(keyA, ask)
	body := readAll(t, resp.Body)
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode, body)
	}
	root := o.span(t, chatSpan)
	call := o.span(t, "provider.call mock1")
	admit := o.span(t, "limiter.admit")

	if root.SpanContext().TraceID() != call.SpanContext().TraceID() || root.SpanContext().TraceID() != admit.SpanContext().TraceID() {
		t.Fatal("the spans are not in one trace")
	}
	if call.Parent().SpanID() != root.SpanContext().SpanID() || admit.Parent().SpanID() != root.SpanContext().SpanID() {
		t.Fatal("the provider call and the limiter check should be children of the request")
	}
	if got := resp.Header.Get("X-Trace-Id"); got != root.SpanContext().TraceID().String() {
		t.Fatalf("X-Trace-Id = %q, want %s", got, root.SpanContext().TraceID())
	}
	a := attrs(root)
	if a["gen_ai.request.model"].AsString() != "smart" || a["gen_ai.response.model"].AsString() != "upstream-large" ||
		a["gen_ai.provider.name"].AsString() != "mock1" || a["llm_gateway.team"].AsString() != "team-a" ||
		a["llm_gateway.outcome"].AsString() != "ok" || a["http.response.status_code"].AsInt64() != 200 {
		t.Fatalf("attributes of the request span: %v", a)
	}
	if a["gen_ai.usage.input_tokens"].AsInt64() == 0 || a["gen_ai.usage.output_tokens"].AsInt64() == 0 || a["llm_gateway.cost_usd"].AsFloat64() <= 0 {
		t.Fatalf("usage and cost are missing: %v", a)
	}
	if attrs(call)["llm_gateway.attempt.outcome"].AsString() != "ok" || attrs(admit)["llm_gateway.limit.allowed"].AsBool() != true {
		t.Fatalf("%v %v", attrs(call), attrs(admit))
	}
}

func TestNoPromptAndNoKeyEverReachesASpan(t *testing.T) {
	o := newObserved(t, `{"requests_per_minute": 100}`, mock.Faults{})
	readAll(t, o.chat(keyA, askWith(`"user": "someone@example.com",`)).Body)
	readAll(t, o.chat("not-a-key", ask).Body)
	for _, s := range o.spans.Ended() {
		var all strings.Builder
		all.WriteString(s.Name())
		for _, kv := range s.Attributes() {
			all.WriteString(" " + string(kv.Key) + "=" + kv.Value.String())
		}
		for _, e := range s.Events() {
			all.WriteString(" " + e.Name)
			for _, kv := range e.Attributes {
				all.WriteString(" " + kv.Value.String())
			}
		}
		for _, secret := range []string{"what is a gateway", keyA, "not-a-key", "someone@example.com"} {
			if strings.Contains(all.String(), secret) {
				t.Fatalf("span %q contains %q: %s", s.Name(), secret, all.String())
			}
		}
	}
}

func TestACallerTraceIsContinued(t *testing.T) {
	o := newObserved(t, `{"requests_per_minute": 100}`, mock.Faults{})
	const parent = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"
	resp := o.do(http.MethodPost, "/v1/chat/completions", keyA, ask, "traceparent", parent)
	readAll(t, resp.Body)
	root := o.span(t, chatSpan)
	if root.SpanContext().TraceID().String() != "0af7651916cd43dd8448eb211c80319c" || root.Parent().SpanID().String() != "b7ad6b7169203331" {
		t.Fatalf("the request span is trace %s with parent %s", root.SpanContext().TraceID(), root.Parent().SpanID())
	}
	if resp.Header.Get("X-Trace-Id") != "0af7651916cd43dd8448eb211c80319c" {
		t.Fatalf("X-Trace-Id = %q", resp.Header.Get("X-Trace-Id"))
	}
}

func TestAnUnsampledCallerTraceStaysUnsampled(t *testing.T) {
	o := newObserved(t, `{}`, mock.Faults{})
	readAll(t, o.do(http.MethodPost, "/v1/chat/completions", keyA, ask, "traceparent", "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-00").Body)
	if n := len(o.spans.Ended()); n != 0 {
		t.Fatalf("%d spans were recorded for a trace its caller chose not to sample", n)
	}
}

func TestOnlyChatRequestsAreTraced(t *testing.T) {
	o := newObserved(t, `{}`, mock.Faults{})
	readAll(t, o.do(http.MethodGet, "/healthz", "", "").Body)
	readAll(t, o.do(http.MethodGet, "/v1/models", keyA, "").Body)
	if n := len(o.spans.Ended()); n != 0 {
		t.Fatalf("%d spans for requests that are not chat completions", n)
	}
	if strings.Contains(o.scrape(), "llm_gateway_requests_total{") {
		t.Fatal("health checks and model lists should not be counted as chat requests")
	}
}

func TestARefusedRequestIsTracedAndNeverReachesAProvider(t *testing.T) {
	o := newObserved(t, `{"requests_per_minute": 1}`, mock.Faults{})
	readAll(t, o.chat(keyA, ask).Body)
	o.spans.Reset()
	resp := o.chat(keyA, ask)
	readAll(t, resp.Body)
	if resp.StatusCode != 429 {
		t.Fatal(resp.StatusCode)
	}
	a := attrs(o.span(t, chatSpan))
	if a["llm_gateway.outcome"].AsString() != "rate_limited" || a["http.response.status_code"].AsInt64() != 429 {
		t.Fatalf("%v", a)
	}
	if got := attrs(o.span(t, "limiter.admit"))["llm_gateway.limit.reason"].AsString(); got != "requests" {
		t.Fatalf("reason %q", got)
	}
	for _, s := range o.spans.Ended() {
		if strings.HasPrefix(s.Name(), "provider.call") {
			t.Fatal("a refused request called a provider")
		}
	}
	if !strings.Contains(o.scrape(), `llm_gateway_limited_total{key="",reason="requests",team="team-a"} 1`) {
		t.Fatalf("the refusal is not counted:\n%s", o.scrape())
	}
}

func TestMetricsCountRequestsTokensAndCost(t *testing.T) {
	o := newObserved(t, `{}`, mock.Faults{})
	resp := o.chat(keyA, ask)
	u := usageOfAnswer(t, readAll(t, resp.Body))
	page := o.scrape()
	for _, want := range []string{
		`llm_gateway_requests_total{model="smart",outcome="ok",provider="mock1",status="200",team="team-a"} 1`,
		fmt.Sprintf(`llm_gateway_tokens_total{direction="prompt",model="smart",provider="mock1",team="team-a"} %d`, u.PromptTokens),
		fmt.Sprintf(`llm_gateway_tokens_total{direction="completion",model="smart",provider="mock1",team="team-a"} %d`, u.CompletionTokens),
		`llm_gateway_upstream_attempts_total{outcome="ok",provider="mock1"} 1`,
		`llm_gateway_request_duration_seconds_count{model="smart",outcome="ok"} 1`,
		`llm_gateway_inflight_requests 0`,
		`llm_gateway_circuit_breaker_state{provider="mock1"} 0`,
		`llm_gateway_limiter_degraded 0`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	cost := float64(u.PromptTokens)*100/1e6 + float64(u.CompletionTokens)*200/1e6
	if !strings.Contains(page, fmt.Sprintf(`llm_gateway_cost_usd_total{model="smart",provider="mock1",team="team-a"} %s`, trimFloat(cost))) {
		t.Errorf("cost %v is not on the page:\n%s", cost, page)
	}
}

func trimFloat(f float64) string {
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.9f", f), "0"), ".")
}

func TestAStreamIsTimedToItsFirstToken(t *testing.T) {
	o := newObserved(t, `{}`, mock.Faults{ChunkDelayMs: 5})
	readAll(t, o.chat(keyA, askStream).Body)
	if page := o.scrape(); !strings.Contains(page, `llm_gateway_time_to_first_token_seconds_count{model="smart",provider="mock1"} 1`) {
		t.Fatalf("no time to first token:\n%s", page)
	}
	if a := attrs(o.span(t, chatSpan)); !a["llm_gateway.stream"].AsBool() || a["llm_gateway.ttft_ms"].AsInt64() < 0 {
		t.Fatalf("%v", a)
	}
}

func TestWhatAClientWritesNeverBecomesALabel(t *testing.T) {
	o := newObserved(t, `{}`, mock.Faults{})
	for i := range 20 {
		readAll(t, o.chat(keyA, fmt.Sprintf(`{"model":"made-up-%d","messages":[{"role":"user","content":"x"}]}`, i)).Body)
	}
	readAll(t, o.chat("some-key-nobody-has", ask).Body)
	page := o.scrape()
	if strings.Contains(page, "made-up-") || strings.Contains(page, "some-key-nobody-has") {
		t.Fatal("client input reached the metrics page")
	}
	if !strings.Contains(page, `llm_gateway_requests_total{model="none",outcome="model_not_found",provider="none",status="404",team="team-a"} 20`) {
		t.Fatalf("unknown models should all land in one series:\n%s", page)
	}
	if !strings.Contains(page, `outcome="unauthorized",provider="none",status="401",team="none"`) {
		t.Fatal("a refused key should be counted under the team none")
	}
}

// --- a chain with a failing first provider ----------------------------------------------------------------------------

type observedChain struct {
	*observed
	m1, m2 *mock.Mock
	got    func() []string // traceparent headers the providers received, in order
}

func newObservedChain(t *testing.T) *observedChain {
	t.Helper()
	m1 := mock.New(mock.Options{Name: "mock1", Faults: mock.Faults{ErrorRate: 1, ErrorStatus: 503}})
	m2 := mock.New(mock.Options{Name: "mock2"})
	var mu sync.Mutex
	var seen []string
	spy := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seen = append(seen, r.URL.Path+" "+r.Header.Get("Traceparent"))
			mu.Unlock()
			h.ServeHTTP(w, r)
		})
	}
	s1, s2 := httptest.NewServer(spy(m1)), httptest.NewServer(spy(m2))
	t.Cleanup(s1.Close)
	t.Cleanup(s2.Close)
	providers := map[string]chat.Provider{
		"mock1": provider.NewOpenAI(provider.OpenAIOptions{Name: "mock1", BaseURL: s1.URL + "/v1", RequestTimeout: 2 * time.Second, StreamIdleTimeout: 2 * time.Second}),
		"mock2": provider.NewOpenAI(provider.OpenAIOptions{Name: "mock2", BaseURL: s2.URL + "/v1", RequestTimeout: 2 * time.Second, StreamIdleTimeout: 2 * time.Second}),
	}
	cfg := parseConfig(1<<20, `[{"alias": "resilient", "targets": [{"provider": "mock1", "model": "a"}, {"provider": "mock2", "model": "b"}]},
		{"alias": "cheap", "targets": [{"provider": "mock2", "model": "c"}]}]`,
		`[{"name": "mock1", "base_url": "http://127.0.0.1:1"}, {"name": "mock2", "base_url": "http://127.0.0.1:1"}]`)
	rec := tracetest.NewSpanRecorder()
	m := metrics.New()
	gw, err := New(cfg, providers, slog.New(slog.NewJSONHandler(io.Discard, nil)), router.WithSleep(noSleep))
	if err != nil {
		t.Fatal(err)
	}
	gw.SetTelemetry(m, sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec)))
	srv := httptest.NewServer(gw)
	t.Cleanup(srv.Close)
	h := &harness{t: t, gw: srv, gateway: gw}
	return &observedChain{
		observed: &observed{limitedGateway: &limitedGateway{harness: h}, spans: rec, metrics: m},
		m1:       m1, m2: m2,
		got: func() []string { mu.Lock(); defer mu.Unlock(); return append([]string(nil), seen...) },
	}
}

const askResilientTraced = `{"model":"resilient","messages":[{"role":"user","content":"what is a gateway"}]}`

func TestEachTryOfAProviderIsASpanAndTheFailedOnesAreErrors(t *testing.T) {
	c := newObservedChain(t)
	resp := c.chat(keyA, askResilientTraced)
	readAll(t, resp.Body)
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	var calls []sdktrace.ReadOnlySpan
	for _, s := range c.spans.Ended() {
		if strings.HasPrefix(s.Name(), "provider.call") {
			calls = append(calls, s)
		}
	}
	if len(calls) != 3 {
		t.Fatalf("%d provider spans, want 3 (two tries of mock1, one of mock2)", len(calls))
	}
	var got []string
	for _, s := range calls {
		got = append(got, s.Name()+"="+attrs(s)["llm_gateway.attempt.outcome"].AsString()+"/"+s.Status().Code.String())
	}
	want := []string{"provider.call mock1=http_503/Error", "provider.call mock1=http_503/Error", "provider.call mock2=ok/Unset"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("\n got %v\nwant %v", got, want)
	}
	root := c.span(t, chatSpan)
	if a := attrs(root); !a["llm_gateway.fallback"].AsBool() || a["llm_gateway.attempts"].AsInt64() != 3 || a["gen_ai.provider.name"].AsString() != "mock2" {
		t.Fatalf("%v", a)
	}
	if root.Status().Code.String() != "Unset" {
		t.Fatalf("a request that was answered is not an error: %v", root.Status())
	}
	page := c.scrape()
	for _, want := range []string{
		`llm_gateway_upstream_attempts_total{outcome="http_503",provider="mock1"} 2`,
		`llm_gateway_upstream_attempts_total{outcome="ok",provider="mock2"} 1`,
		`llm_gateway_fallbacks_total{model="resilient",provider="mock2"} 1`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
}

func TestTheProviderReceivesTheSpanOfItsOwnCallAsParent(t *testing.T) {
	c := newObservedChain(t)
	readAll(t, c.chat(keyA, askResilientTraced).Body)
	var ids []string
	for _, s := range c.spans.Ended() {
		if strings.HasPrefix(s.Name(), "provider.call") {
			ids = append(ids, fmt.Sprintf("00-%s-%s-01", s.SpanContext().TraceID(), s.SpanContext().SpanID()))
		}
	}
	got := c.got()
	if len(got) != 3 || len(ids) != 3 {
		t.Fatalf("%d requests reached providers and %d provider spans: %v", len(got), len(ids), got)
	}
	for i := range got {
		if !strings.HasSuffix(got[i], " "+ids[i]) {
			t.Errorf("request %d carried %q, want the span of attempt %d: %s", i+1, got[i], i+1, ids[i])
		}
	}
}

func TestAnOpenBreakerShowsAsAnEventAndAGauge(t *testing.T) {
	c := newObservedChain(t)
	for range 3 {
		readAll(t, c.chat(keyA, askResilientTraced).Body)
	}
	c.spans.Reset()
	readAll(t, c.chat(keyA, askResilientTraced).Body)
	root := c.span(t, chatSpan)
	var skipped bool
	for _, e := range root.Events() {
		if e.Name == "provider skipped" {
			skipped = true
		}
	}
	if !skipped {
		t.Fatal("the skipped provider is not in the trace")
	}
	page := c.scrape()
	if !strings.Contains(page, `llm_gateway_circuit_breaker_state{provider="mock1"} 1`) ||
		!strings.Contains(page, `llm_gateway_circuit_breaker_transitions_total{provider="mock1",to="open"} 1`) ||
		!strings.Contains(page, `llm_gateway_upstream_attempts_total{outcome="circuit_open",provider="mock1"}`) {
		t.Fatalf("breaker metrics:\n%s", page)
	}
}

func TestADegradedLimiterShowsInTheMetrics(t *testing.T) {
	m := metrics.New()
	clock := &testClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	lm := newBrokenLimiter(clock)
	g := newLimited(t, `{"requests_per_minute": 2}`, lm, mock.Faults{}, clock, func(gw *Gateway) { gw.SetTelemetry(m, nil) })
	readAll(t, g.chat(keyA, ask).Body)
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if !strings.Contains(rec.Body.String(), "llm_gateway_limiter_degraded 1") {
		t.Fatalf("%s", rec.Body.String())
	}
}
