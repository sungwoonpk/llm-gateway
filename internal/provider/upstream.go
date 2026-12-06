// Package provider holds the adapters that talk to upstream LLM services.
package provider

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"time"

	"go.opentelemetry.io/otel/propagation"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
)

const (
	maxResponseBytes = 16 << 20 // a complete answer larger than this is not a chat answer
	maxErrorBytes    = 64 << 10 // an error body is only read for its message
)

// upstream is what every adapter shares: one HTTP client, the two timeouts, and the rules for turning a failed call
// into a chat.UpstreamError. An adapter only decides the URL, the headers and how to translate the bodies.
type upstream struct {
	name    string
	timeout time.Duration
	idle    time.Duration
	client  *http.Client
}

// newUpstream builds the client. It has no overall timeout on purpose, because a streamed answer may legitimately run
// for minutes. The timeouts are applied per call instead.
func newUpstream(name string, timeout, idle time.Duration, rt http.RoundTripper) *upstream {
	if rt == nil {
		rt = &http.Transport{
			Proxy: nil, // an upstream is reached directly, never through a proxy picked up from the environment
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: timeout,
			// The default of two idle connections per host would make a busy gateway open a new connection for
			// most requests.
			MaxIdleConns:        256,
			MaxIdleConnsPerHost: 128,
			IdleConnTimeout:     90 * time.Second,
			ForceAttemptHTTP2:   true,
		}
	}
	return &upstream{name: name, timeout: timeout, idle: idle, client: &http.Client{Transport: rt}}
}

func (u *upstream) fail(status int, body []byte, retryAfter time.Duration, err error) *chat.UpstreamError {
	return &chat.UpstreamError{Provider: u.name, Status: status, Body: body, RetryAfter: retryAfter, Err: err}
}

// post sends a JSON body and turns every non-2xx answer into an UpstreamError. On success the caller owns the body.
func (u *upstream) post(ctx context.Context, url string, header map[string]string, body []byte, stream bool) (*http.Response, error) {
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, u.fail(0, nil, 0, err)
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("User-Agent", "llm-gateway")
	if stream {
		hr.Header.Set("Accept", "text/event-stream")
	}
	// The provider's own trace, if it keeps one, can then join the gateway's. Nothing is added when the request is not
	// being traced.
	propagation.TraceContext{}.Inject(ctx, propagation.HeaderCarrier(hr.Header))
	for k, v := range header {
		hr.Header.Set(k, v)
	}
	resp, err := u.client.Do(hr)
	if err != nil {
		return nil, u.fail(0, nil, 0, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer func() { _ = resp.Body.Close() }()
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
		return nil, u.fail(resp.StatusCode, msg, parseRetryAfter(resp.Header.Get("Retry-After")), nil)
	}
	return resp, nil
}

// readAnswer reads a complete answer, refusing one that is absurdly large.
func (u *upstream) readAnswer(resp *http.Response) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, u.fail(0, nil, 0, fmt.Errorf("reading the answer: %w", err))
	}
	if len(body) > maxResponseBytes {
		return nil, u.fail(0, nil, 0, fmt.Errorf("the answer is larger than %d bytes", maxResponseBytes))
	}
	return body, nil
}

func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}
