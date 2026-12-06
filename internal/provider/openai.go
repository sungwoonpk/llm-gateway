// Package provider holds the adapters that talk to upstream LLM services.
package provider

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
)

const (
	maxResponseBytes = 16 << 20 // a complete answer larger than this is not a chat answer
	maxErrorBytes    = 64 << 10 // an error body is only read for its message
	maxEventBytes    = 1 << 20  // one server-sent event larger than this is a broken stream
)

// OpenAI talks the OpenAI chat-completions protocol. The same adapter serves OpenAI, Ollama and any other server
// that copies the protocol: only the base URL and the key differ.
type OpenAI struct {
	name        string
	url         string
	apiKey      string
	timeout     time.Duration
	idleTimeout time.Duration
	client      *http.Client
}

// OpenAIOptions configures an OpenAI adapter.
type OpenAIOptions struct {
	Name    string
	BaseURL string // without the trailing /chat/completions
	APIKey  string // empty for servers that need none, such as a local Ollama
	// RequestTimeout bounds a whole non-streamed call, and the wait for the response headers of a streamed one.
	RequestTimeout time.Duration
	// StreamIdleTimeout bounds the silence between two chunks of a streamed answer.
	StreamIdleTimeout time.Duration
	// Transport is for tests. The default is a pooled transport sized for a proxy.
	Transport http.RoundTripper
}

// NewOpenAI builds the adapter. The HTTP client has no overall timeout on purpose, because a streamed answer may
// legitimately run for minutes. The timeouts above are applied per call instead.
func NewOpenAI(o OpenAIOptions) *OpenAI {
	rt := o.Transport
	if rt == nil {
		rt = &http.Transport{
			Proxy: nil, // an upstream is reached directly, never through a proxy picked up from the environment
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: o.RequestTimeout,
			// The default of two idle connections per host would make a busy gateway open a new connection for
			// most requests.
			MaxIdleConns:        256,
			MaxIdleConnsPerHost: 128,
			IdleConnTimeout:     90 * time.Second,
			ForceAttemptHTTP2:   true,
		}
	}
	return &OpenAI{
		name:        o.Name,
		url:         o.BaseURL + "/chat/completions",
		apiKey:      o.APIKey,
		timeout:     o.RequestTimeout,
		idleTimeout: o.StreamIdleTimeout,
		client:      &http.Client{Transport: rt},
	}
}

func (p *OpenAI) Name() string { return p.name }

func (p *OpenAI) fail(status int, body []byte, retryAfter time.Duration, err error) *chat.UpstreamError {
	return &chat.UpstreamError{Provider: p.name, Status: status, Body: body, RetryAfter: retryAfter, Err: err}
}

// send performs the call and turns every non-2xx answer into an UpstreamError. On success the caller owns the body.
func (p *OpenAI) send(ctx context.Context, req *chat.Request, model string) (*http.Response, error) {
	body, err := req.Body(model)
	if err != nil {
		return nil, p.fail(0, nil, 0, err)
	}
	hr, err := http.NewRequestWithContext(ctx, http.MethodPost, p.url, bytes.NewReader(body))
	if err != nil {
		return nil, p.fail(0, nil, 0, err)
	}
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set("User-Agent", "llm-gateway")
	if req.Stream {
		hr.Header.Set("Accept", "text/event-stream")
	}
	if p.apiKey != "" {
		hr.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.client.Do(hr)
	if err != nil {
		return nil, p.fail(0, nil, 0, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		defer resp.Body.Close()
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBytes))
		return nil, p.fail(resp.StatusCode, msg, parseRetryAfter(resp.Header.Get("Retry-After")), nil)
	}
	return resp, nil
}

// Chat makes a non-streamed call.
func (p *OpenAI) Chat(ctx context.Context, req *chat.Request, model string) (*chat.Response, error) {
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	resp, err := p.send(ctx, req, model)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return nil, p.fail(0, nil, 0, fmt.Errorf("reading the answer: %w", err))
	}
	if len(body) > maxResponseBytes {
		return nil, p.fail(0, nil, 0, fmt.Errorf("the answer is larger than %d bytes", maxResponseBytes))
	}
	var v struct {
		Usage *chat.Usage `json:"usage"`
	}
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, p.fail(0, nil, 0, fmt.Errorf("the answer is not JSON: %w", err))
	}
	return &chat.Response{Body: body, Usage: v.Usage}, nil
}

// Stream makes a streamed call. It returns once the response headers have arrived. The chunks are read with Recv.
func (p *OpenAI) Stream(ctx context.Context, req *chat.Request, model string) (chat.Stream, error) {
	ctx, cancel := context.WithCancel(ctx)
	resp, err := p.send(ctx, req, model)
	if err != nil {
		cancel()
		return nil, err
	}
	s := &sseStream{
		provider: p.name,
		body:     resp.Body,
		reader:   bufio.NewReaderSize(resp.Body, 64<<10),
		cancel:   cancel,
		idle:     p.idleTimeout,
	}
	s.timer = time.AfterFunc(time.Hour, func() {
		s.idleHit.Store(true)
		cancel()
	})
	s.timer.Stop()
	return s, nil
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

// sseStream reads a text/event-stream body one event at a time.
type sseStream struct {
	provider string
	body     io.ReadCloser
	reader   *bufio.Reader
	cancel   context.CancelFunc
	idle     time.Duration
	timer    *time.Timer
	idleHit  atomic.Bool
	done     bool
}

func (s *sseStream) Recv() (chat.Chunk, error) {
	if s.done {
		return chat.Chunk{}, io.EOF
	}
	s.timer.Reset(s.idle)
	data, err := s.nextEvent()
	s.timer.Stop()
	if err != nil {
		if s.idleHit.Load() {
			return chat.Chunk{}, &chat.UpstreamError{Provider: s.provider, Err: fmt.Errorf("%w (%s)", chat.ErrStreamIdle, s.idle)}
		}
		return chat.Chunk{}, &chat.UpstreamError{Provider: s.provider, Err: err}
	}
	if string(data) == "[DONE]" {
		s.done = true
		return chat.Chunk{}, io.EOF
	}
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte(`{"error"`)) {
		// A server may report a failure as an event after it has already sent a 200.
		return chat.Chunk{}, &chat.UpstreamError{Provider: s.provider, Status: http.StatusInternalServerError, Body: data}
	}
	return parseChunk(data), nil
}

func (s *sseStream) Close() error {
	s.timer.Stop()
	s.cancel()
	return s.body.Close()
}

// nextEvent returns the data of the next event. A stream that ends before "[DONE]" is reported as truncated, because
// a clean end is the only evidence that the answer is complete.
func (s *sseStream) nextEvent() ([]byte, error) {
	var data []byte
	have := false
	for {
		line, err := s.readLine()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil, fmt.Errorf("the stream ended before [DONE]: %w", io.ErrUnexpectedEOF)
			}
			return nil, err
		}
		if len(line) == 0 {
			if have {
				return data, nil
			}
			continue
		}
		if line[0] == ':' { // a comment, used as a keep-alive
			continue
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		if string(field) != "data" {
			continue
		}
		if have {
			data = append(data, '\n')
		}
		data = append(data, value...)
		have = true
		if len(data) > maxEventBytes {
			return nil, fmt.Errorf("an event is larger than %d bytes", maxEventBytes)
		}
	}
}

// readLine reads one line without its terminator, however long it is, up to the event limit.
func (s *sseStream) readLine() ([]byte, error) {
	var line []byte
	for {
		part, isPrefix, err := s.reader.ReadLine()
		if err != nil {
			return nil, err
		}
		line = append(line, part...)
		if len(line) > maxEventBytes {
			return nil, fmt.Errorf("a line is larger than %d bytes", maxEventBytes)
		}
		if !isPrefix {
			return line, nil
		}
	}
}

// parseChunk looks inside a chunk only when it mentions usage, because decoding every chunk of every stream would
// cost far more than the one chunk that carries the numbers.
func parseChunk(data []byte) chat.Chunk {
	c := chat.Chunk{Data: data}
	if !bytes.Contains(data, []byte(`"usage"`)) {
		return c
	}
	var v struct {
		Usage   *chat.Usage       `json:"usage"`
		Choices []json.RawMessage `json:"choices"`
	}
	if json.Unmarshal(data, &v) == nil && v.Usage != nil {
		c.Usage = v.Usage
		c.UsageOnly = len(v.Choices) == 0
	}
	return c
}
