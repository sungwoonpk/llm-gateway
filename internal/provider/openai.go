package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
)

// OpenAI talks the OpenAI chat-completions protocol. The same adapter serves OpenAI, Ollama and any other server
// that copies the protocol: only the base URL and the key differ.
type OpenAI struct {
	*upstream
	url    string
	apiKey string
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

// NewOpenAI builds the adapter.
func NewOpenAI(o OpenAIOptions) *OpenAI {
	return &OpenAI{
		upstream: newUpstream(o.Name, o.RequestTimeout, o.StreamIdleTimeout, o.Transport),
		url:      o.BaseURL + "/chat/completions",
		apiKey:   o.APIKey,
	}
}

func (p *OpenAI) Name() string { return p.name }

func (p *OpenAI) headers() map[string]string {
	if p.apiKey == "" {
		return nil
	}
	return map[string]string{"Authorization": "Bearer " + p.apiKey}
}

// Chat makes a non-streamed call.
func (p *OpenAI) Chat(ctx context.Context, req *chat.Request, model string) (*chat.Response, error) {
	body, err := req.Body(model)
	if err != nil {
		return nil, p.fail(0, nil, 0, err)
	}
	ctx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()
	resp, err := p.post(ctx, p.url, p.headers(), body, false)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	answer, err := p.readAnswer(resp)
	if err != nil {
		return nil, err
	}
	var v struct {
		Usage *chat.Usage `json:"usage"`
	}
	if err := json.Unmarshal(answer, &v); err != nil {
		return nil, p.fail(0, nil, 0, fmt.Errorf("the answer is not JSON: %w", err))
	}
	return &chat.Response{Body: answer, Usage: v.Usage}, nil
}

// Stream makes a streamed call. It returns once the response headers have arrived. The chunks are read with Recv.
func (p *OpenAI) Stream(ctx context.Context, req *chat.Request, model string) (chat.Stream, error) {
	body, err := req.Body(model)
	if err != nil {
		return nil, p.fail(0, nil, 0, err)
	}
	ctx, cancel := context.WithCancel(ctx)
	resp, err := p.post(ctx, p.url, p.headers(), body, true)
	if err != nil {
		cancel()
		return nil, err
	}
	return newEventStream(p.name, resp.Body, cancel, p.idle, p.decode), nil
}

func (p *OpenAI) decode(_ string, data []byte) ([]chat.Chunk, bool, error) {
	if string(data) == "[DONE]" {
		return nil, true, nil
	}
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte(`{"error"`)) {
		// A server may report a failure as an event after it has already sent a 200.
		return nil, false, &chat.UpstreamError{Provider: p.name, Status: http.StatusInternalServerError, Body: data}
	}
	return []chat.Chunk{parseChunk(data)}, false, nil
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
