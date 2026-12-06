package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/trace"

	"github.com/sungwoonpk/llm-gateway/internal/config"
	"github.com/sungwoonpk/llm-gateway/internal/gateway"
	"github.com/sungwoonpk/llm-gateway/internal/httpserve"
	"github.com/sungwoonpk/llm-gateway/internal/metrics"
	"github.com/sungwoonpk/llm-gateway/internal/tracing"
)

// startTelemetry turns on what the configuration asks for: a metrics page on its own listener, and trace export. It
// returns a function that stops both, sending the spans that are still waiting.
func startTelemetry(ctx context.Context, cfg *config.Config, gw *gateway.Gateway, log *slog.Logger) (stop func(), err error) {
	o := cfg.Observability
	var m *metrics.Metrics
	var tp trace.TracerProvider
	var tracer *tracing.Provider
	var stopMetrics = func() {}

	if o.MetricsListen != "" {
		ln, err := net.Listen("tcp", o.MetricsListen)
		if err != nil {
			return nil, err
		}
		m = metrics.New()
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", m.Handler())
		mux.Handle("GET /usage", gw.OperatorUsage())
		mctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			if err := httpserve.Serve(mctx, ln, mux, time.Second); err != nil {
				log.Error("the metrics listener stopped with an error", "error", err.Error())
			}
		}()
		stopMetrics = func() { cancel(); <-done }
		log.Info("serving metrics", "addr", ln.Addr().String(), "path", "/metrics", "usage_path", "/usage")
	}

	if t := o.Tracing; t != nil {
		tracer, err = tracing.New(ctx, tracing.Options{Endpoint: t.OTLPEndpoint, ServiceName: t.ServiceName, SampleRatio: *t.SampleRatio})
		if err != nil {
			stopMetrics()
			return nil, err
		}
		tp = tracer.TracerProvider()
		otel.SetErrorHandler(rateLimitedErrors(log, 30*time.Second))
		// Only the scheme and host are logged: an endpoint may carry credentials.
		attrs := []any{"service", t.ServiceName, "sample_ratio", *t.SampleRatio}
		if u, err := url.Parse(t.OTLPEndpoint); err == nil {
			attrs = append(attrs, "endpoint", u.Scheme+"://"+u.Host)
		}
		log.Info("exporting traces", attrs...)
	}

	gw.SetTelemetry(m, tp)
	return func() {
		stopMetrics()
		if tracer != nil {
			sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := tracer.Shutdown(sctx); err != nil && !errors.Is(err, context.Canceled) {
				log.Warn("some spans could not be sent before shutdown", "error", err.Error())
			}
		}
	}, nil
}

// rateLimitedErrors sends the exporter's errors to the gateway's own log, as JSON like the rest, and says so at most once
// per interval: an unreachable collector would otherwise add a line for every batch of spans.
func rateLimitedErrors(log *slog.Logger, every time.Duration) otel.ErrorHandlerFunc {
	var mu sync.Mutex
	var last time.Time
	var dropped int
	return func(err error) {
		mu.Lock()
		defer mu.Unlock()
		if !last.IsZero() && time.Since(last) < every {
			dropped++
			return
		}
		log.Warn("trace export failed", "error", err.Error(), "similar_errors_since_last_line", dropped)
		last, dropped = time.Now(), 0
	}
}
