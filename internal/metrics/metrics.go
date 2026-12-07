// Package metrics is what the gateway exposes to Prometheus. Every label takes its values from the configuration (teams,
// model aliases, providers) or from a short fixed list (outcomes, status codes, token directions), never from what a
// client sent, so the number of series cannot be grown by a caller.
package metrics

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Prefix starts the name of every metric the gateway defines.
const Prefix = "llm_gateway_"

// Metrics holds the gateway's collectors and the registry that serves them.
type Metrics struct {
	registry *prometheus.Registry

	requests   *prometheus.CounterVec
	duration   *prometheus.HistogramVec
	ttft       *prometheus.HistogramVec
	tokens     *prometheus.CounterVec
	cost       *prometheus.CounterVec
	fallbacks  *prometheus.CounterVec
	inflight   prometheus.Gauge
	attempts   *prometheus.CounterVec
	attemptDur *prometheus.HistogramVec
	breaker    *prometheus.GaugeVec
	transition *prometheus.CounterVec
	limited    *prometheus.CounterVec
	reloads    *prometheus.CounterVec
}

// Latencies of an LLM call run from tens of milliseconds to a minute, so the buckets do too.
var latencyBuckets = []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60}

// New registers the gateway's collectors, and Go runtime and process collectors, in a registry of their own, so that
// nothing else in the process can add series to the page.
func New() *Metrics {
	m := &Metrics{registry: prometheus.NewRegistry()}
	f := func(name, help string) prometheus.Opts { return prometheus.Opts{Name: Prefix + name, Help: help} }
	counter := func(name, help string, labels ...string) *prometheus.CounterVec {
		return prometheus.NewCounterVec(prometheus.CounterOpts(f(name, help)), labels)
	}
	hist := func(name, help string, labels ...string) *prometheus.HistogramVec {
		return prometheus.NewHistogramVec(prometheus.HistogramOpts{Name: Prefix + name, Help: help, Buckets: latencyBuckets}, labels)
	}
	m.requests = counter("requests_total", "Requests that reached the gateway's chat endpoint, by how they ended.", "team", "model", "provider", "status", "outcome")
	m.duration = hist("request_duration_seconds", "Time from the request arriving to the last byte leaving, streams included.", "model", "outcome")
	m.ttft = hist("time_to_first_token_seconds", "Time from the request arriving to the first chunk of a streamed answer leaving.", "model", "provider")
	m.tokens = counter("tokens_total", "Tokens used, as reported by the provider that answered.", "team", "model", "provider", "direction")
	m.cost = counter("cost_usd_total", "Dollars spent, from the price of the target that answered. Only for targets that have a price.", "team", "model", "provider")
	m.fallbacks = counter("fallbacks_total", "Requests answered by a provider other than the first in the chain.", "model", "provider")
	m.inflight = prometheus.NewGauge(prometheus.GaugeOpts(f("inflight_requests", "Chat requests being served right now.")))
	m.attempts = counter("upstream_attempts_total", "Tries of a provider, and decisions not to try one, by what came of them.", "provider", "outcome")
	m.attemptDur = hist("upstream_attempt_duration_seconds", "How long one try of a provider took; for a stream, until its first chunk.", "provider")
	m.breaker = prometheus.NewGaugeVec(prometheus.GaugeOpts(f("circuit_breaker_state", "0 closed, 1 open, 2 half open.")), []string{"provider"})
	m.transition = counter("circuit_breaker_transitions_total", "Changes of a circuit breaker's state, by the state it changed to.", "provider", "to")
	m.limited = counter("limited_total", "Requests refused by a limit: requests, tokens, budget, or unavailable (the limit store was down and the policy is deny). The key label is the key whose own limit refused the request, and empty when the team's limit did.", "team", "key", "reason")

	m.reloads = counter("config_reloads_total", "Attempts to reload the configuration, by result: ok, invalid (the file could not be read or is not valid), needs_restart (it differs in settings that are only read at start-up) or failed.", "result")

	m.registry.MustRegister(
		m.requests, m.duration, m.ttft, m.tokens, m.cost, m.fallbacks, m.inflight, m.attempts, m.attemptDur,
		m.breaker, m.transition, m.limited, m.reloads,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return m
}

// Handler serves the metrics in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
}

// Registry is for tests and for checking what is registered.
func (m *Metrics) Registry() *prometheus.Registry { return m.registry }

// Request is what is known about a chat request when it ends.
type Request struct {
	Team     string
	Model    string // the alias, or "none" when the request never resolved to one
	Provider string // the provider that answered, or "none"
	Status   int
	Outcome  string
	Duration time.Duration
	// TTFT is zero for a request that did not stream.
	TTFT             time.Duration
	Fallback         bool
	PromptTokens     int64
	CompletionTokens int64
	// CostUSD is zero when the answering target has no price.
	CostUSD float64
}

// ObserveRequest records a finished chat request.
func (m *Metrics) ObserveRequest(r Request) {
	team := orNone(r.Team)
	model, provider := orNone(r.Model), orNone(r.Provider)
	m.requests.WithLabelValues(team, model, provider, strconv.Itoa(r.Status), r.Outcome).Inc()
	m.duration.WithLabelValues(model, r.Outcome).Observe(r.Duration.Seconds())
	if r.TTFT > 0 {
		m.ttft.WithLabelValues(model, provider).Observe(r.TTFT.Seconds())
	}
	if r.Fallback {
		m.fallbacks.WithLabelValues(model, provider).Inc()
	}
	if r.PromptTokens > 0 {
		m.tokens.WithLabelValues(team, model, provider, "prompt").Add(float64(r.PromptTokens))
	}
	if r.CompletionTokens > 0 {
		m.tokens.WithLabelValues(team, model, provider, "completion").Add(float64(r.CompletionTokens))
	}
	if r.CostUSD > 0 {
		m.cost.WithLabelValues(team, model, provider).Add(r.CostUSD)
	}
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// Inflight changes the number of requests being served by delta.
func (m *Metrics) Inflight(delta float64) { m.inflight.Add(delta) }

// Attempt records one try of a provider.
func (m *Metrics) Attempt(provider, outcome string, took time.Duration) {
	m.attempts.WithLabelValues(provider, outcome).Inc()
	m.attemptDur.WithLabelValues(provider).Observe(took.Seconds())
}

// Skipped records a decision not to call a provider.
func (m *Metrics) Skipped(provider, reason string) {
	m.attempts.WithLabelValues(provider, reason).Inc()
}

// Slow records a call that has waited longer than the provider's slow_after and was counted against its circuit breaker
// while it is still running. It shares the attempts counter, under the outcome "slow".
func (m *Metrics) Slow(provider string) { m.attempts.WithLabelValues(provider, "slow").Inc() }

// BreakerState sets a provider's circuit breaker gauge without counting a transition, for the start.
func (m *Metrics) BreakerState(provider string, state int) {
	m.breaker.WithLabelValues(provider).Set(float64(state))
}

// BreakerChanged records a transition of a provider's circuit breaker.
func (m *Metrics) BreakerChanged(provider string, state int, name string) {
	m.breaker.WithLabelValues(provider).Set(float64(state))
	m.transition.WithLabelValues(provider, name).Inc()
}

// Limited records a request refused by a limit.
func (m *Metrics) Limited(team, key, reason string) {
	m.limited.WithLabelValues(team, key, reason).Inc()
}

// ConfigReload records an attempt to reload the configuration and how it ended.
func (m *Metrics) ConfigReload(result string) { m.reloads.WithLabelValues(result).Inc() }

// Gauge registers a gauge whose value is read when Prometheus scrapes, for things that are state and not events.
func (m *Metrics) Gauge(name, help string, value func() float64) {
	m.registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Name: Prefix + name, Help: help}, value))
}
