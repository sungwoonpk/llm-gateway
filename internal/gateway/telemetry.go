package gateway

import (
	"context"
	"net/http"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/sungwoonpk/llm-gateway/internal/metrics"
	"github.com/sungwoonpk/llm-gateway/internal/router"
)

const (
	tracerName = "github.com/sungwoonpk/llm-gateway"
	chatPath   = "/v1/chat/completions"
)

// telemetry is what the gateway reports to Prometheus and OpenTelemetry. Both parts are optional: a gateway that is
// not given them records nothing and pays almost nothing. It is also the router's Observer, which is how every try of
// a provider becomes a span and a count.
type telemetry struct {
	tracer  trace.Tracer
	metrics *metrics.Metrics
}

var _ router.Observer = (*telemetry)(nil)

func newTelemetry() *telemetry {
	return &telemetry{tracer: noop.NewTracerProvider().Tracer(tracerName)}
}

// SetTelemetry turns on metrics, tracing or both. Either may be nil. It must be called before the gateway serves
// requests.
func (g *Gateway) SetTelemetry(m *metrics.Metrics, tp trace.TracerProvider) {
	if tp != nil {
		g.tel.tracer = tp.Tracer(tracerName)
	}
	g.tel.metrics = m
	if m == nil {
		return
	}
	for name, st := range g.router.Status() {
		m.BreakerState(name, int(st.State))
	}
	m.Gauge("limiter_degraded", "1 while the limit store is being skipped because it failed, 0 otherwise.", func() float64 {
		if g.limiter.Degraded() {
			return 1
		}
		return 0
	})
}

func (t *telemetry) reloaded(result string) {
	if t.metrics != nil {
		t.metrics.ConfigReload(result)
	}
}

func (t *telemetry) AttemptStart(ctx context.Context, provider, model string) (context.Context, func(string)) {
	ctx, span := t.tracer.Start(ctx, "provider.call "+provider, trace.WithSpanKind(trace.SpanKindClient),
		trace.WithAttributes(attribute.String("gen_ai.provider.name", provider), attribute.String("gen_ai.request.model", model)))
	start := time.Now()
	return ctx, func(outcome string) {
		span.SetAttributes(attribute.String("llm_gateway.attempt.outcome", outcome))
		if outcome != "ok" && outcome != "client_gone" {
			span.SetStatus(codes.Error, outcome)
		}
		span.End()
		if t.metrics != nil {
			t.metrics.Attempt(provider, outcome, time.Since(start))
		}
	}
}

func (t *telemetry) Skipped(ctx context.Context, provider, reason string) {
	trace.SpanFromContext(ctx).AddEvent("provider skipped", trace.WithAttributes(
		attribute.String("gen_ai.provider.name", provider), attribute.String("llm_gateway.skip.reason", reason)))
	if t.metrics != nil {
		t.metrics.Skipped(provider, reason)
	}
}

func (t *telemetry) Slow(ctx context.Context, provider string) {
	trace.SpanFromContext(ctx).AddEvent("provider call is slow", trace.WithAttributes(attribute.String("gen_ai.provider.name", provider)))
	if t.metrics != nil {
		t.metrics.Slow(provider)
	}
}

// breakerChanged is called by the router when a circuit breaker changes state.
func (t *telemetry) breakerChanged(provider string, to router.State) {
	if t.metrics != nil {
		t.metrics.BreakerChanged(provider, int(to), to.String())
	}
}

func isChat(r *http.Request) bool { return r.Method == http.MethodPost && r.URL.Path == chatPath }

// begin starts the span of a chat request, joined to the caller's trace when the request carries one. Requests other
// than chat completions, such as health checks, are not traced.
func (t *telemetry) begin(r *http.Request) (context.Context, trace.Span) {
	ctx := propagation.TraceContext{}.Extract(r.Context(), propagation.HeaderCarrier(r.Header))
	if !isChat(r) {
		return ctx, nil
	}
	if t.metrics != nil {
		t.metrics.Inflight(1)
	}
	return t.tracer.Start(ctx, "POST "+chatPath, trace.WithSpanKind(trace.SpanKindServer))
}

// end records a finished chat request in the span and in the metrics. cost is in dollars.
func (t *telemetry) end(span trace.Span, in *info, status int, took time.Duration, cost float64) {
	if span == nil {
		return
	}
	if t.metrics != nil {
		t.metrics.Inflight(-1)
		req := metrics.Request{
			Team: in.team, Model: in.alias, Provider: in.provider, Status: status, Outcome: in.outcome,
			Duration: took, TTFT: in.ttft, Fallback: in.fallback, CostUSD: cost,
		}
		if in.usage != nil {
			req.PromptTokens, req.CompletionTokens = int64(in.usage.PromptTokens), int64(in.usage.CompletionTokens)
		}
		t.metrics.ObserveRequest(req)
	}
	// Names follow the OpenTelemetry conventions for generative AI where they have one. No prompt, no answer and no key
	// is ever put in a span, only counts and names from the configuration.
	attrs := []attribute.KeyValue{
		attribute.String("http.request.method", http.MethodPost),
		attribute.String("http.route", chatPath),
		attribute.Int("http.response.status_code", status),
		attribute.String("gen_ai.operation.name", "chat"),
		attribute.String("llm_gateway.request_id", in.id),
		attribute.String("llm_gateway.outcome", in.outcome),
		attribute.Bool("llm_gateway.stream", in.stream),
		attribute.Bool("llm_gateway.fallback", in.fallback),
		attribute.Int("llm_gateway.attempts", len(in.attempts)),
	}
	add := func(k, v string) {
		if v != "" {
			attrs = append(attrs, attribute.String(k, v))
		}
	}
	add("llm_gateway.team", in.team)
	add("gen_ai.request.model", in.alias)
	add("gen_ai.response.model", in.upstreamModel)
	add("gen_ai.provider.name", in.provider)
	if in.usage != nil {
		attrs = append(attrs, attribute.Int("gen_ai.usage.input_tokens", in.usage.PromptTokens), attribute.Int("gen_ai.usage.output_tokens", in.usage.CompletionTokens))
	}
	if cost > 0 {
		attrs = append(attrs, attribute.Float64("llm_gateway.cost_usd", cost))
	}
	if in.ttft > 0 {
		attrs = append(attrs, attribute.Int64("llm_gateway.ttft_ms", in.ttft.Milliseconds()))
	}
	span.SetAttributes(attrs...)
	if status >= http.StatusInternalServerError {
		span.SetStatus(codes.Error, in.outcome)
	}
	span.End()
}

// limited counts a request refused by a limit. key is the id of the key whose own limit refused it, or empty when the
// team's limit did.
func (t *telemetry) limited(team, key, reason string) {
	if t.metrics != nil {
		t.metrics.Limited(team, key, reason)
	}
}

func traceIDHeader(span trace.Span) string {
	if sc := span.SpanContext(); sc.IsValid() {
		return sc.TraceID().String()
	}
	return ""
}
