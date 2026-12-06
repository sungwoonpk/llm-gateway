package mock

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// The mock also speaks the Anthropic Messages API, on POST /v1/messages, with the same faults. It is strict where the
// real API is strict: unknown fields, a missing max_tokens, a temperature above 1 and empty text blocks are all
// refused, so a translation that leaks an OpenAI-only field or forgets a required one fails a test instead of
// passing quietly.

type messagesRequest struct {
	Model         string            `json:"model"`
	MaxTokens     int               `json:"max_tokens"`
	System        json.RawMessage   `json:"system"`
	Messages      []message         `json:"messages"`
	Temperature   *float64          `json:"temperature"`
	TopP          *float64          `json:"top_p"`
	TopK          *int              `json:"top_k"`
	StopSequences []string          `json:"stop_sequences"`
	Stream        bool              `json:"stream"`
	Metadata      map[string]string `json:"metadata"`
}

func anthropicError(w http.ResponseWriter, status int, msg string) {
	typ := "api_error"
	switch status {
	case http.StatusBadRequest:
		typ = "invalid_request_error"
	case http.StatusUnauthorized:
		typ = "authentication_error"
	case http.StatusForbidden:
		typ = "permission_error"
	case http.StatusNotFound:
		typ = "not_found_error"
	case http.StatusTooManyRequests:
		typ = "rate_limit_error"
	case 529:
		typ = "overloaded_error"
	}
	writeJSON(w, status, map[string]any{"type": "error", "error": map[string]any{"type": typ, "message": msg}})
}

// validate reports what the real API would refuse.
func (r *messagesRequest) validate() error {
	switch {
	case r.Model == "":
		return errors.New("model: field required")
	case r.MaxTokens <= 0:
		return errors.New("max_tokens: field required and must be positive")
	case len(r.Messages) == 0:
		return errors.New("messages: at least one message is required")
	case r.Temperature != nil && (*r.Temperature < 0 || *r.Temperature > 1):
		return errors.New("temperature: must be between 0 and 1")
	}
	for i, m := range r.Messages {
		if m.Role != "user" && m.Role != "assistant" {
			return fmt.Errorf("messages.%d.role: must be user or assistant, system goes in the top-level system field", i)
		}
		if strings.TrimSpace(textOf(m.Content)) == "" && !hasImage(m.Content) {
			return fmt.Errorf("messages.%d.content: text content blocks must be non-empty", i)
		}
	}
	return nil
}

func hasImage(raw json.RawMessage) bool {
	var parts []struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return false
	}
	for _, p := range parts {
		if p.Type == "image" {
			return true
		}
	}
	return false
}

func (m *Mock) messages(w http.ResponseWriter, r *http.Request) {
	m.requests.Add(1)
	if m.apiKey != "" && r.Header.Get("x-api-key") != m.apiKey {
		anthropicError(w, http.StatusUnauthorized, "invalid x-api-key")
		return
	}
	if r.Header.Get("anthropic-version") == "" {
		anthropicError(w, http.StatusBadRequest, "anthropic-version header is required")
		return
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, 8<<20))
	dec.DisallowUnknownFields()
	var in messagesRequest
	if err := dec.Decode(&in); err != nil {
		anthropicError(w, http.StatusBadRequest, "invalid request: "+err.Error())
		return
	}
	if err := in.validate(); err != nil {
		anthropicError(w, http.StatusBadRequest, err.Error())
		return
	}

	f, proceed := m.gate(w, r, func(status int, msg string) { anthropicError(w, status, msg) })
	if !proceed {
		return
	}

	req := request{Model: in.Model, Messages: in.Messages, Stream: in.Stream, MaxTokens: in.MaxTokens}
	words, finish := m.reply(req)
	usage := usageOf(req, len(words))
	stop := "end_turn"
	if finish == "length" {
		stop = "max_tokens"
	}
	id := fmt.Sprintf("msg_mock_%s_%d", m.name, m.seq.Add(1))
	m.served.Add(1)

	if !in.Stream {
		writeJSON(w, http.StatusOK, map[string]any{
			"id": id, "type": "message", "role": "assistant", "model": in.Model,
			"content":     []any{map[string]any{"type": "text", "text": join(words)}},
			"stop_reason": stop, "stop_sequence": nil,
			"usage": map[string]int{"input_tokens": usage["prompt_tokens"], "output_tokens": usage["completion_tokens"]},
		})
		return
	}
	m.streamMessages(w, r, f, in, id, words, stop, usage)
}

func (m *Mock) streamMessages(w http.ResponseWriter, r *http.Request, f Faults, in messagesRequest, id string, words []string, stop string, usage map[string]int) {
	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	send := func(event string, v any) bool {
		b, err := json.Marshal(v)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b); err != nil {
			return false
		}
		return rc.Flush() == nil
	}

	ok := send("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": id, "type": "message", "role": "assistant", "model": in.Model, "content": []any{},
		"stop_reason": nil, "usage": map[string]int{"input_tokens": usage["prompt_tokens"], "output_tokens": 1},
	}}) &&
		send("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}}) &&
		send("ping", map[string]any{"type": "ping"})
	if !ok {
		return
	}
	for i, word := range words {
		if f.CutStreamAfter > 0 && i >= f.CutStreamAfter {
			panic(http.ErrAbortHandler)
		}
		if f.ChunkDelayMs > 0 && !sleep(r, time.Duration(f.ChunkDelayMs)*time.Millisecond) {
			return
		}
		text := word
		if i > 0 {
			text = " " + word
		}
		if !send("content_block_delta", map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": text}}) {
			return
		}
	}
	if f.CutStreamAfter > 0 && len(words) >= f.CutStreamAfter {
		panic(http.ErrAbortHandler)
	}
	_ = send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}) &&
		send("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stop, "stop_sequence": nil}, "usage": map[string]int{"output_tokens": usage["completion_tokens"]}}) &&
		send("message_stop", map[string]any{"type": "message_stop"})
}
