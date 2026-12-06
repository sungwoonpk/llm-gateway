package provider

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
)

const (
	anthropicVersion  = "2023-06-01"
	defaultMaxTokens  = 4096
	anthropicEndpoint = "/v1/messages"
)

// Anthropic talks the Anthropic Messages API and presents it as the OpenAI protocol: requests are translated on the
// way out and answers, streamed ones included, on the way back.
type Anthropic struct {
	*upstream
	url       string
	apiKey    string
	maxTokens int
	now       func() time.Time
}

// AnthropicOptions configures an Anthropic adapter.
type AnthropicOptions struct {
	Name    string
	BaseURL string // without /v1/messages, for example https://api.anthropic.com
	APIKey  string
	// DefaultMaxTokens is used when the client sends neither max_tokens nor max_completion_tokens, because the
	// Messages API requires one.
	DefaultMaxTokens  int
	RequestTimeout    time.Duration
	StreamIdleTimeout time.Duration
	// Transport is for tests.
	Transport http.RoundTripper
}

// NewAnthropic builds the adapter.
func NewAnthropic(o AnthropicOptions) *Anthropic {
	if o.DefaultMaxTokens <= 0 {
		o.DefaultMaxTokens = defaultMaxTokens
	}
	return &Anthropic{
		upstream:  newUpstream(o.Name, o.RequestTimeout, o.StreamIdleTimeout, o.Transport),
		url:       o.BaseURL + anthropicEndpoint,
		apiKey:    o.APIKey,
		maxTokens: o.DefaultMaxTokens,
		now:       time.Now,
	}
}

func (p *Anthropic) Name() string { return p.name }

func (p *Anthropic) headers() map[string]string {
	h := map[string]string{"anthropic-version": anthropicVersion}
	if p.apiKey != "" {
		h["x-api-key"] = p.apiKey
	}
	return h
}

// Chat makes a non-streamed call.
func (p *Anthropic) Chat(ctx context.Context, req *chat.Request, model string) (*chat.Response, error) {
	body, err := toAnthropic(p.name, req, model, p.maxTokens)
	if err != nil {
		return nil, err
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
	out, usage, err := fromAnthropic(answer, p.now())
	if err != nil {
		return nil, p.fail(0, nil, 0, fmt.Errorf("the answer is not a Messages answer: %w", err))
	}
	if !json.Valid(out) {
		return nil, p.fail(0, nil, 0, fmt.Errorf("the translated answer is not JSON"))
	}
	return &chat.Response{Body: out, Usage: usage}, nil
}

// Stream makes a streamed call, translating each event to an OpenAI chunk as it arrives.
func (p *Anthropic) Stream(ctx context.Context, req *chat.Request, model string) (chat.Stream, error) {
	body, err := toAnthropic(p.name, req, model, p.maxTokens)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	resp, err := p.post(ctx, p.url, p.headers(), body, true)
	if err != nil {
		cancel()
		return nil, err
	}
	state := &anthropicStream{provider: p.name, now: p.now}
	return newEventStream(p.name, resp.Body, cancel, p.idle, state.decode), nil
}
