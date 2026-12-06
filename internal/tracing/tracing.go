// Package tracing sets up OpenTelemetry tracing for the gateway: spans go to an OTLP endpoint over HTTP.
package tracing

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// Options say where spans go and how many are kept.
type Options struct {
	// Endpoint is the base URL of an OTLP/HTTP receiver, for example http://tempo:4318. Spans are posted to its
	// /v1/traces.
	Endpoint    string
	ServiceName string
	// SampleRatio is the share of new traces that are kept, between 0 and 1. A request that arrives with a trace
	// context already decided by its caller follows the caller.
	SampleRatio float64
	// BatchTimeout is how long spans wait to be sent in a batch. Zero means one second.
	BatchTimeout time.Duration
}

// Provider owns the exporter. Shutdown it to send what is still waiting.
type Provider struct {
	tp *sdktrace.TracerProvider
}

// New starts exporting. It does not connect at once: an exporter that cannot reach its endpoint drops spans and
// reports it, and does not hold up requests.
func New(ctx context.Context, o Options) (*Provider, error) {
	if o.Endpoint == "" {
		return nil, errors.New("tracing: an endpoint is required")
	}
	u, err := url.Parse(o.Endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("tracing: %q is not an http or https URL", o.Endpoint)
	}
	// The exporter posts to exactly the path it is given, so the receiver's path is added here.
	u.Path = strings.TrimRight(u.Path, "/") + "/v1/traces"
	exp, err := otlptracehttp.New(ctx, otlptracehttp.WithEndpointURL(u.String()), otlptracehttp.WithTimeout(5*time.Second))
	if err != nil {
		return nil, err
	}
	if o.ServiceName == "" {
		o.ServiceName = "llm-gateway"
	}
	if o.BatchTimeout == 0 {
		o.BatchTimeout = time.Second
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp, sdktrace.WithBatchTimeout(o.BatchTimeout)),
		sdktrace.WithResource(resource.NewSchemaless(attribute.String("service.name", o.ServiceName))),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(o.SampleRatio))),
	)
	return &Provider{tp: tp}, nil
}

// TracerProvider is what the gateway takes its tracer from.
func (p *Provider) TracerProvider() trace.TracerProvider { return p.tp }

// Shutdown sends the spans that are still waiting and stops. It gives up when ctx ends.
func (p *Provider) Shutdown(ctx context.Context) error { return p.tp.Shutdown(ctx) }
