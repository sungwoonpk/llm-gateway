// Package chat holds the types every other package agrees on: the client's request in OpenAI chat-completions form,
// the Provider interface that upstream adapters implement, and the stream and error types they return.
package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"time"
)

// Usage is the token accounting an upstream reports.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

// Response is a complete, non-streamed answer. Body is the upstream's JSON, passed on unchanged.
type Response struct {
	Body  []byte
	Usage *Usage
}

// Chunk is one server-sent event of a streamed answer. Data is the JSON payload without the "data: " prefix.
type Chunk struct {
	Data  []byte
	Usage *Usage
	// UsageOnly marks the final accounting chunk, which carries usage and no choices. The gateway asks for it so
	// that it can count tokens, and drops it again when the client did not ask for it.
	UsageOnly bool
}

// Stream yields the chunks of a streamed answer. Recv returns io.EOF after the last chunk. Any other error means
// the stream ended abnormally. Close must always be called.
type Stream interface {
	Recv() (Chunk, error)
	Close() error
}

// Provider is one upstream. Both methods take the client's request and the model name the upstream knows, so an
// adapter for a provider with a different wire format can translate.
type Provider interface {
	Name() string
	Chat(ctx context.Context, req *Request, model string) (*Response, error)
	Stream(ctx context.Context, req *Request, model string) (Stream, error)
}

// UpstreamError is a failure of one call to an upstream. Status is zero when no HTTP answer arrived at all, and Err
// then holds the transport error.
type UpstreamError struct {
	Provider   string
	Status     int
	Body       []byte
	RetryAfter time.Duration
	Err        error
}

func (e *UpstreamError) Error() string {
	switch {
	case e.Status != 0:
		return fmt.Sprintf("provider %s answered %d: %s", e.Provider, e.Status, Message(e.Body))
	case e.Err != nil:
		return fmt.Sprintf("provider %s: %v", e.Provider, e.Err)
	}
	return fmt.Sprintf("provider %s failed", e.Provider)
}

func (e *UpstreamError) Unwrap() error { return e.Err }

// UnsupportedError means this provider cannot express this request, for example a request that uses tools sent to an
// adapter that does not translate them. It is a fact about the pairing of the request and the provider, not a
// mistake in the request: another provider in the chain may serve it, so a router moves on instead of giving up.
type UnsupportedError struct {
	Provider string
	Feature  string
}

func (e *UnsupportedError) Error() string {
	return fmt.Sprintf("provider %s cannot serve this request: %s is not supported", e.Provider, e.Feature)
}

// ErrStreamIdle is returned by a stream that produced nothing for longer than its idle limit.
var ErrStreamIdle = errors.New("stream idle for too long")

// IsTimeout reports whether err is a deadline of any kind, including a network timeout and an idle stream.
func IsTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrStreamIdle) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// Message pulls the human-readable text out of an OpenAI-style error body, and falls back to the start of the body.
func Message(body []byte) string {
	var v struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &v) == nil && v.Error.Message != "" {
		return v.Error.Message
	}
	body = bytes.TrimSpace(body)
	if len(body) > 200 {
		body = body[:200]
	}
	if len(body) == 0 {
		return "(empty body)"
	}
	return string(body)
}

// Request is a chat-completions request. Only the fields the gateway acts on are decoded. Every other field is kept
// as raw JSON and forwarded untouched, so a parameter the gateway has never heard of still reaches the upstream.
type Request struct {
	Model  string
	Stream bool
	// WantsUsage is true when the client asked for the usage chunk of a streamed answer.
	WantsUsage bool
	fields     map[string]json.RawMessage
}

// ParseRequest checks the parts of a request the gateway depends on and rejects the rest of the world's mistakes
// early, with a message that names the field.
func ParseRequest(body []byte) (*Request, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, fmt.Errorf("the body is not a JSON object: %w", err)
	}
	if fields == nil {
		return nil, errors.New("the body is not a JSON object")
	}
	r := &Request{fields: fields}

	raw, ok := fields["model"]
	if !ok || json.Unmarshal(raw, &r.Model) != nil || r.Model == "" {
		return nil, errors.New(`"model" is required and must be a non-empty string`)
	}
	var messages []json.RawMessage
	if raw, ok := fields["messages"]; !ok || json.Unmarshal(raw, &messages) != nil || len(messages) == 0 {
		return nil, errors.New(`"messages" is required and must be a non-empty array`)
	}
	if raw, ok := fields["stream"]; ok && string(raw) != "null" {
		if json.Unmarshal(raw, &r.Stream) != nil {
			return nil, errors.New(`"stream" must be a boolean`)
		}
	}
	if raw, ok := fields["stream_options"]; ok && string(raw) != "null" {
		var so struct {
			IncludeUsage bool `json:"include_usage"`
		}
		if json.Unmarshal(raw, &so) != nil {
			return nil, errors.New(`"stream_options" must be an object`)
		}
		r.WantsUsage = so.IncludeUsage
	}
	return r, nil
}

// Raw returns one top-level field of the request exactly as the client sent it.
func (r *Request) Raw(name string) (json.RawMessage, bool) {
	v, ok := r.fields[name]
	return v, ok
}

// FieldNames lists the top-level fields of the request, in no particular order.
func (r *Request) FieldNames() []string {
	names := make([]string, 0, len(r.fields))
	for k := range r.fields {
		names = append(names, k)
	}
	return names
}

// Body renders the request for an upstream: the same JSON, with the model replaced by the upstream's own name. For a
// streamed request the usage chunk is always switched on, because the gateway counts tokens from it.
func (r *Request) Body(model string) ([]byte, error) {
	out := make(map[string]json.RawMessage, len(r.fields)+1)
	for k, v := range r.fields {
		out[k] = v
	}
	m, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	out["model"] = m
	if r.Stream {
		so := map[string]json.RawMessage{}
		if raw, ok := r.fields["stream_options"]; ok && string(raw) != "null" {
			if err := json.Unmarshal(raw, &so); err != nil {
				return nil, err
			}
		}
		so["include_usage"] = json.RawMessage("true")
		if out["stream_options"], err = json.Marshal(so); err != nil {
			return nil, err
		}
	}
	return json.Marshal(out)
}
