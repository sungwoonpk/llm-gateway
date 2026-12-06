package metrics

import (
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
)

func TestARequestIsCountedByHowItEnded(t *testing.T) {
	m := New()
	m.ObserveRequest(Request{Team: "search", Model: "smart", Provider: "mock-openai", Status: 200, Outcome: "ok", Duration: 120 * time.Millisecond})
	m.ObserveRequest(Request{Team: "search", Model: "smart", Provider: "mock-openai", Status: 200, Outcome: "ok", Duration: 80 * time.Millisecond})
	m.ObserveRequest(Request{Team: "search", Model: "smart", Status: 502, Outcome: "upstream_error", Duration: time.Second})

	if got := testutil.ToFloat64(m.requests.WithLabelValues("search", "smart", "mock-openai", "200", "ok")); got != 2 {
		t.Fatalf("200s: %v", got)
	}
	if got := testutil.ToFloat64(m.requests.WithLabelValues("search", "smart", "none", "502", "upstream_error")); got != 1 {
		t.Fatalf("a request nothing answered has the provider none: %v", got)
	}
	if n := testutil.CollectAndCount(m.duration); n != 2 {
		t.Fatalf("duration series: %d, want one per model and outcome", n)
	}
}

func TestTokensCostAndFallbacksAreOnlyCountedWhenThereIsSomethingToCount(t *testing.T) {
	m := New()
	m.ObserveRequest(Request{Team: "t", Model: "m", Provider: "p", Status: 200, Outcome: "ok"})
	if n := testutil.CollectAndCount(m.tokens) + testutil.CollectAndCount(m.cost) + testutil.CollectAndCount(m.fallbacks) + testutil.CollectAndCount(m.ttft); n != 0 {
		t.Fatalf("%d series for a request with no tokens, no price, no fallback and no stream", n)
	}
	m.ObserveRequest(Request{Team: "t", Model: "m", Provider: "p2", Status: 200, Outcome: "ok", Fallback: true,
		TTFT: 300 * time.Millisecond, PromptTokens: 10, CompletionTokens: 25, CostUSD: 0.0004})
	if got := testutil.ToFloat64(m.tokens.WithLabelValues("t", "m", "p2", "prompt")); got != 10 {
		t.Fatalf("prompt tokens %v", got)
	}
	if got := testutil.ToFloat64(m.tokens.WithLabelValues("t", "m", "p2", "completion")); got != 25 {
		t.Fatalf("completion tokens %v", got)
	}
	if got := testutil.ToFloat64(m.cost.WithLabelValues("t", "m", "p2")); got != 0.0004 {
		t.Fatalf("cost %v", got)
	}
	if got := testutil.ToFloat64(m.fallbacks.WithLabelValues("m", "p2")); got != 1 {
		t.Fatalf("fallbacks %v", got)
	}
	if n := testutil.CollectAndCount(m.ttft); n != 1 {
		t.Fatalf("ttft series %d", n)
	}
}

func TestAttemptsIncludeTheOnesThatWereSkipped(t *testing.T) {
	m := New()
	m.Attempt("a", "ok", 50*time.Millisecond)
	m.Attempt("a", "http_503", 10*time.Millisecond)
	m.Skipped("a", "circuit_open")
	for outcome, want := range map[string]float64{"ok": 1, "http_503": 1, "circuit_open": 1} {
		if got := testutil.ToFloat64(m.attempts.WithLabelValues("a", outcome)); got != want {
			t.Errorf("%s: %v, want %v", outcome, got, want)
		}
	}
	// A skipped provider took no time, so it has no place in the duration histogram.
	if n := testutil.CollectAndCount(m.attemptDur); n != 1 {
		t.Fatalf("duration series %d", n)
	}
}

func TestTheBreakerGaugeFollowsTheState(t *testing.T) {
	m := New()
	m.BreakerState("a", 0)
	m.BreakerChanged("a", 1, "open")
	if got := testutil.ToFloat64(m.breaker.WithLabelValues("a")); got != 1 {
		t.Fatalf("state %v", got)
	}
	m.BreakerChanged("a", 2, "half_open")
	m.BreakerChanged("a", 0, "closed")
	if got := testutil.ToFloat64(m.breaker.WithLabelValues("a")); got != 0 {
		t.Fatalf("state %v", got)
	}
	if got := testutil.ToFloat64(m.transition.WithLabelValues("a", "open")); got != 1 {
		t.Fatalf("transitions to open %v", got)
	}
}

func TestInflightGoesUpAndDown(t *testing.T) {
	m := New()
	m.Inflight(1)
	m.Inflight(1)
	m.Inflight(-1)
	if got := testutil.ToFloat64(m.inflight); got != 1 {
		t.Fatalf("%v", got)
	}
}

func TestLimitedCountsByReason(t *testing.T) {
	m := New()
	m.Limited("t", "", "requests")
	m.Limited("t", "", "requests")
	m.Limited("t", "", "budget")
	m.Limited("t", "ci-bot", "requests")
	if got := testutil.ToFloat64(m.limited.WithLabelValues("t", "", "requests")); got != 2 {
		t.Fatalf("%v", got)
	}
	if got := testutil.ToFloat64(m.limited.WithLabelValues("t", "ci-bot", "requests")); got != 1 {
		t.Fatalf("a refusal by one key's own limit is counted under that key: %v", got)
	}
}

func TestAGaugeIsReadAtScrapeTime(t *testing.T) {
	m := New()
	v := 0.0
	m.Gauge("limiter_degraded", "1 while the limit store is being skipped.", func() float64 { return v })
	scrape := func() string {
		rec := httptest.NewRecorder()
		m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
		b, _ := io.ReadAll(rec.Body)
		return string(b)
	}
	if !strings.Contains(scrape(), "llm_gateway_limiter_degraded 0") {
		t.Fatal("expected 0")
	}
	v = 1
	if !strings.Contains(scrape(), "llm_gateway_limiter_degraded 1") {
		t.Fatal("expected 1 after the value changed")
	}
}

func TestThePageHasTheGatewaysMetricsAndTheRuntimesAndNothingElse(t *testing.T) {
	m := New()
	m.ObserveRequest(Request{Team: "t", Model: "m", Provider: "p", Status: 200, Outcome: "ok", Duration: time.Millisecond})
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	body := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("%d %s", rec.Code, rec.Header().Get("Content-Type"))
	}
	for _, want := range []string{"llm_gateway_requests_total{", "llm_gateway_request_duration_seconds_bucket{", "go_goroutines", "process_cpu_seconds_total"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	for _, line := range strings.Split(body, "\n") {
		name, _, _ := strings.Cut(line, " ")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.HasPrefix(name, "llm_gateway_") && !strings.HasPrefix(name, "go_") && !strings.HasPrefix(name, "process_") {
			t.Errorf("an unexpected series on the page: %s", line)
		}
	}
}

func TestMetricNamesFollowThePrometheusConventions(t *testing.T) {
	m := New()
	m.ObserveRequest(Request{Team: "t", Model: "m", Provider: "p", Status: 200, Outcome: "ok", Duration: time.Millisecond, TTFT: time.Millisecond, Fallback: true, PromptTokens: 1, CompletionTokens: 1, CostUSD: 1})
	m.Attempt("p", "ok", time.Millisecond)
	m.BreakerChanged("p", 1, "open")
	m.Limited("t", "", "requests")
	if problems, err := testutil.GatherAndLint(m.registry); err != nil {
		t.Fatal(err)
	} else {
		for _, p := range problems {
			if strings.HasPrefix(p.Metric, "llm_gateway_") {
				t.Errorf("%s: %s", p.Metric, p.Text)
			}
		}
	}
}
