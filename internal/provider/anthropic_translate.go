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
	Tools         []anthropicTool    `json:"tools,omitempty"`
	ToolChoice    *anthropicChoice   `json:"tool_choice,omitempty"`
}

type anthropicTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type anthropicChoice struct {
	Type                   string `json:"type"`
	Name                   string `json:"name,omitempty"`
	DisableParallelToolUse bool   `json:"disable_parallel_tool_use,omitempty"`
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
	// A tool the model calls (tool_use) and what came of it (tool_result).
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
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
var fieldsRefused = []string{"functions", "function_call", "response_format", "logprobs", "top_logprobs", "audio", "modalities", "prediction"}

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
	case "functions":
		l, ok := v.([]any)
		return v == nil || (ok && len(l) == 0)
	case "modalities":
		l, ok := v.([]any)
		return v == nil || (ok && len(l) == 1 && l[0] == "text")
	case "response_format":
		m, ok := v.(map[string]any)
		return v == nil || (ok && m["type"] == "text")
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
	if err := addTools(provider, req, &out); err != nil {
		return nil, err
	}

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
		Role         string          `json:"role"`
		Content      json.RawMessage `json:"content"`
		ToolCalls    json.RawMessage `json:"tool_calls"`
		ToolCallID   string          `json:"tool_call_id"`
		FunctionCall json.RawMessage `json:"function_call"`
	}
	if err := json.Unmarshal(raw, &messages); err != nil {
		return nil, no("messages in a shape the translator cannot read")
	}
	var system []string
	toolTurns := false    // the conversation has tool calls or results in it
	afterResults := false // the last message written is a user message made of tool results
	for _, m := range messages {
		if len(m.FunctionCall) > 0 && string(m.FunctionCall) != "null" || m.Role == "function" {
			return nil, no("function calls in messages (the legacy form: use tools)")
		}
		hasCalls := len(m.ToolCalls) > 0 && string(m.ToolCalls) != "null"
		if hasCalls && m.Role != "assistant" || m.ToolCallID != "" && m.Role != "tool" {
			return nil, no("tool calls or results in a message of the wrong role")
		}
		if m.Role == "tool" {
			toolTurns = true
			block, err := toolResult(provider, m.ToolCallID, m.Content)
			if err != nil {
				return nil, err
			}
			if afterResults { // the results of parallel calls go together, in one user message
				last := &out.Messages[len(out.Messages)-1]
				last.Content = append(last.Content.([]anthropicBlock), block)
			} else {
				out.Messages = append(out.Messages, anthropicMessage{Role: "user", Content: []anthropicBlock{block}})
			}
			afterResults = true
			continue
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
			if m.Role == "assistant" {
				for _, b := range blocks {
					if b.Type != "text" {
						return nil, no("anything but text in an assistant message")
					}
				}
				if hasCalls {
					toolTurns = true
					calls, err := toolUses(provider, m.ToolCalls)
					if err != nil {
						return nil, err
					}
					blocks = append(blocks, calls...)
				}
			}
			if len(blocks) == 0 {
				continue // Anthropic refuses empty text blocks, so an empty message is left out
			}
			if m.Role == "user" && afterResults { // what the user says next follows the results, in the same message
				last := &out.Messages[len(out.Messages)-1]
				last.Content = append(last.Content.([]anthropicBlock), blocks...)
				afterResults = false
				continue
			}
			afterResults = false
			if len(blocks) == 1 && blocks[0].Type == "text" {
				out.Messages = append(out.Messages, anthropicMessage{Role: m.Role, Content: blocks[0].Text})
			} else {
				out.Messages = append(out.Messages, anthropicMessage{Role: m.Role, Content: blocks})
			}
		default:
			return nil, no("the message role " + fmt.Sprintf("%q", m.Role))
		}
	}
	if toolTurns && len(out.Tools) == 0 {
		return nil, no("tool calls and results in messages without the tools they belong to")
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
		Type  string          `json:"type"`
		Text  string          `json:"text"`
		ID    string          `json:"id"`
		Name  string          `json:"name"`
		Input json.RawMessage `json:"input"`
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

// argumentsOf is the input of a tool call as OpenAI carries it, a string of JSON. A call with no input has none to show.
func argumentsOf(input json.RawMessage) string {
	if len(bytes.TrimSpace(input)) == 0 || string(input) == "null" {
		return "{}"
	}
	var buf bytes.Buffer
	if json.Compact(&buf, input) != nil {
		return string(input)
	}
	return buf.String()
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
	var calls []any
	for _, c := range a.Content {
		switch c.Type {
		case "text":
			text.WriteString(c.Text)
		case "tool_use":
			calls = append(calls, map[string]any{
				"id": c.ID, "type": "function",
				"function": map[string]any{"name": c.Name, "arguments": argumentsOf(c.Input)},
			})
		}
	}
	message := map[string]any{"role": "assistant", "content": text.String()}
	if len(calls) > 0 {
		message["tool_calls"] = calls
		if text.Len() == 0 {
			message["content"] = nil // as OpenAI says it when a message is only calls
		}
	}
	u := usageOf(a.Usage.InputTokens, a.Usage.OutputTokens)
	out, err := json.Marshal(map[string]any{
		"id": chatID(a.ID), "object": "chat.completion", "created": now.Unix(), "model": a.Model,
		"choices": []any{map[string]any{
			"index":         0,
			"message":       message,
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
	// tools are the tool_use blocks of this answer, by the index of their block. OpenAI numbers the calls of a message
	// from 0, whatever blocks came before them.
	tools map[int]*streamedCall
}

type streamedCall struct {
	index int
	// sawArguments is whether any of the input has been forwarded. A call that has none gets "{}", because a client
	// that parses the arguments once the call is complete would fail on an empty string.
	sawArguments bool
}

// toolChunk is a chunk that carries part of one tool call.
func (a *anthropicStream) toolChunk(call map[string]any) chat.Chunk {
	return a.chunk(map[string]any{"tool_calls": []any{call}}, nil)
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
			Type        string `json:"type"`
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Index        int `json:"index"`
		ContentBlock struct {
			Type string `json:"type"`
			Text string `json:"text"`
			ID   string `json:"id"`
			Name string `json:"name"`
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
		switch {
		case ev.ContentBlock.Type == "text" && ev.ContentBlock.Text != "":
			return []chat.Chunk{a.chunk(map[string]any{"content": ev.ContentBlock.Text}, nil)}, false, nil
		case ev.ContentBlock.Type == "tool_use":
			if a.tools == nil {
				a.tools = map[int]*streamedCall{}
			}
			call := &streamedCall{index: len(a.tools)}
			a.tools[ev.Index] = call
			return []chat.Chunk{a.toolChunk(map[string]any{
				"index": call.index, "id": ev.ContentBlock.ID, "type": "function",
				"function": map[string]any{"name": ev.ContentBlock.Name, "arguments": ""},
			})}, false, nil
		}
	case "content_block_delta":
		switch {
		case ev.Delta.Type == "text_delta" && ev.Delta.Text != "":
			return []chat.Chunk{a.chunk(map[string]any{"content": ev.Delta.Text}, nil)}, false, nil
		case ev.Delta.Type == "input_json_delta" && ev.Delta.PartialJSON != "":
			if call := a.tools[ev.Index]; call != nil {
				call.sawArguments = true
				return []chat.Chunk{a.toolChunk(map[string]any{
					"index": call.index, "function": map[string]any{"arguments": ev.Delta.PartialJSON},
				})}, false, nil
			}
		}
	case "content_block_stop":
		if call := a.tools[ev.Index]; call != nil && !call.sawArguments {
			call.sawArguments = true
			return []chat.Chunk{a.toolChunk(map[string]any{
				"index": call.index, "function": map[string]any{"arguments": "{}"},
			})}, false, nil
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
	// ping, thinking deltas, and events from the future: nothing to forward.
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
