package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/sungwoonpk/llm-gateway/internal/mock"
)

func headerSpy(t *testing.T) (http.Handler, func() string) {
	t.Helper()
	m := mock.New(mock.Options{Name: "up"})
	var mu sync.Mutex
	var seen string
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			seen = r.Header.Get("Traceparent")
			mu.Unlock()
			m.ServeHTTP(w, r)
		}), func() string {
			mu.Lock()
			defer mu.Unlock()
			return seen
		}
}

func tracedContext() context.Context {
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16},
		SpanID:     trace.SpanID{1, 2, 3, 4, 5, 6, 7, 8},
		TraceFlags: trace.FlagsSampled,
	})
	return trace.ContextWithSpanContext(context.Background(), sc)
}

func TestTheTraceContextReachesTheProvider(t *testing.T) {
	h, seen := headerSpy(t)
	p := newProvider(t, h)
	if _, err := p.Chat(tracedContext(), request(t, plain), "m"); err != nil {
		t.Fatal(err)
	}
	if got, want := seen(), "00-0102030405060708090a0b0c0d0e0f10-0102030405060708-01"; got != want {
		t.Fatalf("traceparent = %q, want %q", got, want)
	}
}

func TestAStreamedCallCarriesItToo(t *testing.T) {
	h, seen := headerSpy(t)
	p := newProvider(t, h)
	st, err := p.Stream(tracedContext(), request(t, streamed), "m")
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Close()
	if seen() == "" {
		t.Fatal("no traceparent on a streamed call")
	}
}

func TestNothingIsAddedWhenTheRequestIsNotTraced(t *testing.T) {
	h, seen := headerSpy(t)
	p := newProvider(t, h)
	if _, err := p.Chat(context.Background(), request(t, plain), "m"); err != nil {
		t.Fatal(err)
	}
	if got := seen(); got != "" {
		t.Fatalf("traceparent = %q on an untraced request", got)
	}
}

func TestTheAnthropicAdapterCarriesItToo(t *testing.T) {
	m := mock.New(mock.Options{Name: "up"})
	var mu sync.Mutex
	var seen string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = r.Header.Get("Traceparent")
		mu.Unlock()
		m.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	p := NewAnthropic(AnthropicOptions{Name: "up", BaseURL: srv.URL, RequestTimeout: 2 * time.Second, StreamIdleTimeout: 2 * time.Second})
	if _, err := p.Chat(tracedContext(), request(t, plain), "m"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if seen == "" {
		t.Fatal("no traceparent")
	}
}
