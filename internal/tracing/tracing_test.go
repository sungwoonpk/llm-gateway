package tracing

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

// receiver is a stand-in for an OTLP/HTTP endpoint such as Tempo's.
type receiver struct {
	mu    sync.Mutex
	paths []string
	reqs  []*collector.ExportTraceServiceRequest
}

func newReceiver(t *testing.T) (*receiver, *httptest.Server) {
	t.Helper()
	r := &receiver{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		var msg collector.ExportTraceServiceRequest
		if err := proto.Unmarshal(b, &msg); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		r.mu.Lock()
		r.paths = append(r.paths, req.URL.Path)
		r.reqs = append(r.reqs, &msg)
		r.mu.Unlock()
		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write([]byte{})
	}))
	t.Cleanup(srv.Close)
	return r, srv
}

func (r *receiver) spans() (names []string, service string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, req := range r.reqs {
		for _, rs := range req.ResourceSpans {
			for _, a := range rs.Resource.Attributes {
				if a.Key == "service.name" {
					service = a.Value.GetStringValue()
				}
			}
			for _, ss := range rs.ScopeSpans {
				for _, s := range ss.Spans {
					names = append(names, s.Name)
				}
			}
		}
	}
	return names, service
}

func TestSpansReachTheEndpointAsOTLP(t *testing.T) {
	rec, srv := newReceiver(t)
	p, err := New(context.Background(), Options{Endpoint: srv.URL, ServiceName: "gw-test", SampleRatio: 1, BatchTimeout: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	_, span := p.TracerProvider().Tracer("t").Start(context.Background(), "hello")
	span.End()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	names, service := rec.spans()
	if len(names) != 1 || names[0] != "hello" || service != "gw-test" {
		t.Fatalf("spans %v from service %q", names, service)
	}
	if rec.paths[0] != "/v1/traces" {
		t.Fatalf("posted to %q, want /v1/traces", rec.paths[0])
	}
}

func TestAZeroSampleRatioKeepsNothing(t *testing.T) {
	rec, srv := newReceiver(t)
	p, err := New(context.Background(), Options{Endpoint: srv.URL, SampleRatio: 0, BatchTimeout: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	_, span := p.TracerProvider().Tracer("t").Start(context.Background(), "dropped")
	if span.SpanContext().IsSampled() {
		t.Fatal("the span should not be sampled")
	}
	span.End()
	_ = p.Shutdown(context.Background())
	if names, _ := rec.spans(); len(names) != 0 {
		t.Fatalf("%v were exported", names)
	}
}

func TestAnUnreachableEndpointDoesNotBlockOrFail(t *testing.T) {
	p, err := New(context.Background(), Options{Endpoint: "http://127.0.0.1:1", SampleRatio: 1, BatchTimeout: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, span := p.TracerProvider().Tracer("t").Start(context.Background(), "x")
	span.End()
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("starting and ending a span waited for the endpoint")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = p.Shutdown(ctx) // may report that it could not send; it must return
}

func TestAnEndpointIsRequired(t *testing.T) {
	if _, err := New(context.Background(), Options{}); err == nil {
		t.Fatal("expected an error")
	}
}

func TestAnEndpointMustBeAnHTTPURL(t *testing.T) {
	for _, bad := range []string{"tempo:4318", "ftp://tempo", "http://", "://x"} {
		if _, err := New(context.Background(), Options{Endpoint: bad}); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestAPathOnTheEndpointIsKept(t *testing.T) {
	rec, srv := newReceiver(t)
	p, err := New(context.Background(), Options{Endpoint: srv.URL + "/otel/", SampleRatio: 1, BatchTimeout: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	_, span := p.TracerProvider().Tracer("t").Start(context.Background(), "x")
	span.End()
	_ = p.Shutdown(context.Background())
	if len(rec.paths) != 1 || rec.paths[0] != "/otel/v1/traces" {
		t.Fatalf("%v", rec.paths)
	}
}
