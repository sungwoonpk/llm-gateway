package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
)

// The Anthropic Messages API is not the OpenAI protocol, so a request and its answer have to be translated both ways.
// What is supported, what is dropped and what is refused is written down in docs/anthropic-translation.md. The rule
// behind it: a field that only tunes the answer may be dropped, a field that would change what the request means is
// refused with chat.UnsupportedError, so that a router can try another provider instead of answering something the
// client did not ask for.

type anthropicRequest struct {
	Model         string             `json:"model"`
	MaxTokens     int                `json:"max_tokens"`
	System        string             `json:"system,omitempty"`
	Messages      []anthropicMessage `json:"messages"`
	Temperature   *float64           `json:"temperature,omitempty"`
	TopP          *float64           `json:"top_p,omitempty"`
	StopSequences []string           `json:"stop_sequences,omitempty"`
	Stream        bool               `json:"stream,omitempty"`
	Metadata      *anthropicMetadata `json:"metadata,omitempty"`
}

type anthropicMetadata struct {
	UserID string `json:"user_id"`
}

type anthropicMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"` // a string, or a list of blocks
}

type anthropicBlock struct {
	Type   string           `json:"type"`
	Text   string           `json:"text,omitempty"`
	Source *anthropicSource `json:"source,omitempty"`
}

type anthropicSource struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	URL       string `json:"url,omitempty"`
}

// Every other field of the request is dropped: penalties, seed, logit_bias, store, service_tier, metadata and anything the
// gateway has never heard of only tune or label the answer, and have no Anthropic equivalent. Anthropic refuses unknown
// fields, so they cannot be passed on as they are for an OpenAI provider.

// fieldsRefused would change what the request means if they were dropped.
var fieldsRefused = []string{"tools", "tool_choice", "functions", "function_call", "response_format", "logprobs", "top_logprobs", "audio", "modalities", "prediction"}

// asksForNothing recognises the values that some clients send on every request to say that they want nothing from a
// field, so that refusing them would refuse almost every request from those clients.
func asksForNothing(field string, raw json.RawMessage) bool {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return false
	}
	switch field {
	case "logprobs":
		return v == nil || v == false
	case "tools", "functions":
		l, ok := v.([]any)
		return v == nil || (ok && len(l) == 0)
	case "modalities":
		l, ok := v.([]any)
		return v == nil || (ok && len(l) == 1 && l[0] == "text")
	case "response_format":
		m, ok := v.(map[string]any)
		return v == nil || (ok && m["type"] == "text")
	case "tool_choice":
		return v == nil || v == "none"
	}
	return v == nil
}

func toAnthropic(provider string, req *chat.Request, model string, defaultMaxTokens int) ([]byte, error) {
	no := func(feature string) error { return &chat.UnsupportedError{Provider: provider, Feature: feature} }

	for _, f := range fieldsRefused {
		raw, ok := req.Raw(f)
		if ok && !asksForNothing(f, raw) {
			return nil, no(f)
		}
	}
	if raw, ok := req.Raw("n"); ok && string(raw) != "1" && string(raw) != "null" {
		return nil, no("n above 1")
	}

	out := anthropicRequest{Model: model, MaxTokens: defaultMaxTokens, Stream: req.Stream}

	for _, name := range []string{"max_tokens", "max_completion_tokens"} {
		if raw, ok := req.Raw(name); ok && string(raw) != "null" {
			var n int
			if json.Unmarshal(raw, &n) != nil || n <= 0 {
				return nil, no(name + " that is not a positive integer")
			}
			out.MaxTokens = n
			break
		}
	}
	if raw, ok := req.Raw("temperature"); ok && string(raw) != "null" {
		var t float64
		if json.Unmarshal(raw, &t) != nil {
			return nil, no("a temperature that is not a number")
		}
		if t > 1 { // OpenAI allows up to 2, Anthropic up to 1
			t = 1
		}
		out.Temperature = &t
	}
	if raw, ok := req.Raw("top_p"); ok && string(raw) != "null" {
		var t float64
		if json.Unmarshal(raw, &t) != nil {
			return nil, no("a top_p that is not a number")
		}
		out.TopP = &t
	}
	if raw, ok := req.Raw("stop"); ok && string(raw) != "null" {
		var one string
		var many []string
		switch {
		case json.Unmarshal(raw, &one) == nil:
			out.StopSequences = []string{one}
		case json.Unmarshal(raw, &many) == nil:
			out.StopSequences = many
		default:
			return nil, no("a stop value that is neither a string nor a list of strings")
		}
	}
	if raw, ok := req.Raw("user"); ok && string(raw) != "null" {
		var u string
		if json.Unmarshal(raw, &u) == nil && u != "" {
			out.Metadata = &anthropicMetadata{UserID: u}
		}
	}

	raw, _ := req.Raw("messages")
	var messages []struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		ToolCalls  json.RawMessage `json:"tool_calls"`
		ToolCallID string          `json:"tool_call_id"`
	}
	if err := json.Unmarshal(raw, &messages); err != nil {
		return nil, no("messages in a shape the translator cannot read")
	}
	var system []string
	for _, m := range messages {
		if len(m.ToolCalls) > 0 && string(m.ToolCalls) != "null" || m.ToolCallID != "" || m.Role == "tool" || m.Role == "function" {
			return nil, no("tool calls and tool results in messages")
		}
		blocks, err := contentBlocks(provider, m.Content)
		if err != nil {
			return nil, err
		}
		switch m.Role {
		case "system", "developer":
			for _, b := range blocks {
				if b.Type != "text" {
					return nil, no("anything but text in a system message")
				}
				system = append(system, b.Text)
			}
		case "user", "assistant":
			if len(blocks) == 0 {
				continue // Anthropic refuses empty text blocks, so an empty message is left out
			}
			if m.Role == "assistant" {
				for _, b := range blocks {
					if b.Type != "text" {
						return nil, no("anything but text in an assistant message")
					}
				}
			}
			if len(blocks) == 1 && blocks[0].Type == "text" {
				out.Messages = append(out.Messages, anthropicMessage{Role: m.Role, Content: blocks[0].Text})
			} else {
				out.Messages = append(out.Messages, anthropicMessage{Role: m.Role, Content: blocks})
			}
		default:
			return nil, no("the message role " + fmt.Sprintf("%q", m.Role))
		}
	}
	if len(out.Messages) == 0 {
		return nil, no("a request with no user or assistant message")
	}
	out.System = strings.Join(system, "\n\n")
	return json.Marshal(out)
}

// contentBlocks reads message content in both of its shapes: a string, or a list of typed parts.
func contentBlocks(provider string, raw json.RawMessage) ([]anthropicBlock, error) {
	no := func(feature string) error { return &chat.UnsupportedError{Provider: provider, Feature: feature} }
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		if s == "" {
			return nil, nil
		}
		return []anthropicBlock{{Type: "text", Text: s}}, nil
	}
	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return nil, no("message content that is neither a string nor a list of parts")
	}
	var blocks []anthropicBlock
	for _, p := range parts {
		switch p.Type {
		case "text":
			if p.Text != "" {
				blocks = append(blocks, anthropicBlock{Type: "text", Text: p.Text})
			}
		case "image_url":
			src, ok := imageSource(p.ImageURL.URL)
			if !ok {
				return nil, no("an image that is neither a base64 data URL nor an https URL")
			}
			blocks = append(blocks, anthropicBlock{Type: "image", Source: src})
		default:
			return nil, no("content parts of type " + fmt.Sprintf("%q", p.Type))
		}
	}
	return blocks, nil
}

func imageSource(url string) (*anthropicSource, bool) {
	if rest, ok := strings.CutPrefix(url, "data:"); ok {
		meta, data, found := strings.Cut(rest, ",")
		media, enc, _ := strings.Cut(meta, ";")
		if !found || enc != "base64" || !strings.HasPrefix(media, "image/") || data == "" {
			return nil, false
		}
		return &anthropicSource{Type: "base64", MediaType: media, Data: data}, true
	}
	if strings.HasPrefix(url, "https://") {
		return &anthropicSource{Type: "url", URL: url}, true
	}
	return nil, false
}

type anthropicResponse struct {
	ID      string `json:"id"`
	Model   string `json:"model"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	StopReason string `json:"stop_reason"`
	Usage      struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

func finishReason(stop string) any {
	switch stop {
	case "":
		return nil
	case "end_turn", "stop_sequence", "pause_turn":
		return "stop"
	case "max_tokens", "model_context_window_exceeded":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	}
	return "stop"
}

func chatID(id string) string { return "chatcmpl-" + strings.TrimPrefix(id, "msg_") }

func usageOf(in, out int) *chat.Usage {
	return &chat.Usage{PromptTokens: in, CompletionTokens: out, TotalTokens: in + out}
}

// fromAnthropic turns a complete Messages answer into a chat completion.
func fromAnthropic(body []byte, now time.Time) ([]byte, *chat.Usage, error) {
	var a anthropicResponse
	if err := json.Unmarshal(body, &a); err != nil {
		return nil, nil, err
	}
	var text strings.Builder
	for _, c := range a.Content {
		if c.Type == "text" {
			text.WriteString(c.Text)
		}
	}
	u := usageOf(a.Usage.InputTokens, a.Usage.OutputTokens)
	out, err := json.Marshal(map[string]any{
		"id": chatID(a.ID), "object": "chat.completion", "created": now.Unix(), "model": a.Model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       map[string]any{"role": "assistant", "content": text.String()},
			"finish_reason": finishReason(a.StopReason),
		}},
		"usage": u,
	})
	return out, u, err
}

// anthropicStream translates the events of one streamed answer. It keeps the little that later events need from
// earlier ones: the id and model come in message_start, the input tokens too, and the output tokens at the end.
type anthropicStream struct {
	provider string
	now      func() time.Time
	id       string
	model    string
	created  int64
	input    int
	output   int
}

func (a *anthropicStream) chunk(delta map[string]any, finish any) chat.Chunk {
	b, _ := json.Marshal(map[string]any{
		"id": a.id, "object": "chat.completion.chunk", "created": a.created, "model": a.model,
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
	})
	return chat.Chunk{Data: b}
}

func (a *anthropicStream) usageChunk() chat.Chunk {
	u := usageOf(a.input, a.output)
	b, _ := json.Marshal(map[string]any{
		"id": a.id, "object": "chat.completion.chunk", "created": a.created, "model": a.model,
		"choices": []any{}, "usage": u,
	})
	return chat.Chunk{Data: b, Usage: u, UsageOnly: true}
}

func (a *anthropicStream) decode(_ string, data []byte) ([]chat.Chunk, bool, error) {
	var ev struct {
		Type    string `json:"type"`
		Message struct {
			ID    string `json:"id"`
			Model string `json:"model"`
			Usage struct {
				InputTokens  int `json:"input_tokens"`
				OutputTokens int `json:"output_tokens"`
			} `json:"usage"`
		} `json:"message"`
		Delta struct {
			Type       string `json:"type"`
			Text       string `json:"text"`
			StopReason string `json:"stop_reason"`
		} `json:"delta"`
		ContentBlock struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content_block"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &ev); err != nil {
		return nil, false, &chat.UpstreamError{Provider: a.provider, Err: fmt.Errorf("an event is not JSON: %w", err)}
	}
	switch ev.Type {
	case "message_start":
		a.id, a.model, a.created = chatID(ev.Message.ID), ev.Message.Model, a.now().Unix()
		a.input, a.output = ev.Message.Usage.InputTokens, ev.Message.Usage.OutputTokens
		return []chat.Chunk{a.chunk(map[string]any{"role": "assistant", "content": ""}, nil)}, false, nil
	case "content_block_start":
		if ev.ContentBlock.Type == "text" && ev.ContentBlock.Text != "" {
			return []chat.Chunk{a.chunk(map[string]any{"content": ev.ContentBlock.Text}, nil)}, false, nil
		}
	case "content_block_delta":
		if ev.Delta.Type == "text_delta" && ev.Delta.Text != "" {
			return []chat.Chunk{a.chunk(map[string]any{"content": ev.Delta.Text}, nil)}, false, nil
		}
	case "message_delta":
		if ev.Usage.OutputTokens > 0 {
			a.output = ev.Usage.OutputTokens
		}
		if ev.Usage.InputTokens > 0 {
			a.input = ev.Usage.InputTokens
		}
		if ev.Delta.StopReason != "" {
			return []chat.Chunk{a.chunk(map[string]any{}, finishReason(ev.Delta.StopReason))}, false, nil
		}
	case "message_stop":
		return []chat.Chunk{a.usageChunk()}, true, nil
	case "error":
		return nil, false, &chat.UpstreamError{Provider: a.provider, Status: errorStatus(ev.Error.Type), Body: bytes.Clone(data)}
	}
	// ping, content_block_stop, thinking and tool deltas, and events from the future: nothing to forward.
	return nil, false, nil
}

// errorStatus maps the error type of an in-stream error event to the HTTP status Anthropic uses for the same error,
// so that the router treats it the way it would treat the status.
func errorStatus(t string) int {
	switch t {
	case "invalid_request_error":
		return http.StatusBadRequest
	case "authentication_error":
		return http.StatusUnauthorized
	case "permission_error":
		return http.StatusForbidden
	case "not_found_error":
		return http.StatusNotFound
	case "request_too_large":
		return http.StatusRequestEntityTooLarge
	case "rate_limit_error":
		return http.StatusTooManyRequests
	case "overloaded_error":
		return 529
	}
	return http.StatusInternalServerError
}
