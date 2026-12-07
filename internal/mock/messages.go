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
	Messages      []wireMessage     `json:"messages"`
	Tools         []wireTool        `json:"tools"`
	ToolChoice    *wireToolChoice   `json:"tool_choice"`
	Temperature   *float64          `json:"temperature"`
	TopP          *float64          `json:"top_p"`
	TopK          *int              `json:"top_k"`
	StopSequences []string          `json:"stop_sequences"`
	Stream        bool              `json:"stream"`
	Metadata      map[string]string `json:"metadata"`
}

// wireMessage has no tool_calls field: the Anthropic API carries tool calls as blocks in the content, and refuses the
// OpenAI field.
type wireMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type wireTool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"input_schema"`
}

type wireToolChoice struct {
	Type                   string `json:"type"`
	Name                   string `json:"name"`
	DisableParallelToolUse bool   `json:"disable_parallel_tool_use"`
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

// block is one entry of a message's content, with the fields of every kind of block that the mock knows.
type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	Source    json.RawMessage `json:"source"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

// blocksOf reads content in both of its shapes. A string is one text block.
func blocksOf(raw json.RawMessage) ([]block, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return []block{{Type: "text", Text: s}}, nil
	}
	var bs []block
	if err := json.Unmarshal(raw, &bs); err != nil {
		return nil, errors.New("content must be a string or a list of content blocks")
	}
	return bs, nil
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
	if err := r.validateTools(); err != nil {
		return err
	}
	var pending map[string]bool // the tool calls of the assistant message before, which the next message must answer
	usedTools := false
	for i, m := range r.Messages {
		if m.Role != "user" && m.Role != "assistant" {
			return fmt.Errorf("messages.%d.role: must be user or assistant, system goes in the top-level system field", i)
		}
		blocks, err := blocksOf(m.Content)
		if err != nil {
			return fmt.Errorf("messages.%d.content: %w", i, err)
		}
		if len(blocks) == 0 {
			return fmt.Errorf("messages.%d.content: at least one content block is required", i)
		}
		answered := map[string]bool{}
		calls := map[string]bool{}
		sawOther := false
		for j, b := range blocks {
			where := fmt.Sprintf("messages.%d.content.%d", i, j)
			switch b.Type {
			case "text":
				if strings.TrimSpace(b.Text) == "" {
					return fmt.Errorf("%s.text: text content blocks must be non-empty", where)
				}
				sawOther = true
			case "image":
				sawOther = true
			case "tool_use":
				usedTools = true
				if m.Role != "assistant" {
					return fmt.Errorf("%s: tool_use blocks are only allowed in assistant messages", where)
				}
				var input map[string]any
				if b.ID == "" || !toolNamePattern.MatchString(b.Name) || json.Unmarshal(b.Input, &input) != nil || input == nil {
					return fmt.Errorf("%s: a tool_use block needs an id, a valid name and an input that is an object", where)
				}
				if calls[b.ID] {
					return fmt.Errorf("%s.id: %q is used twice", where, b.ID)
				}
				calls[b.ID] = true
			case "tool_result":
				usedTools = true
				if m.Role != "user" {
					return fmt.Errorf("%s: tool_result blocks are only allowed in user messages", where)
				}
				if sawOther {
					return fmt.Errorf("%s: tool_result blocks must come before any other content in the message", where)
				}
				if !pending[b.ToolUseID] {
					return fmt.Errorf("%s.tool_use_id: %q has no tool_use in the message before", where, b.ToolUseID)
				}
				if answered[b.ToolUseID] {
					return fmt.Errorf("%s.tool_use_id: %q is answered twice", where, b.ToolUseID)
				}
				answered[b.ToolUseID] = true
				if len(b.Content) > 0 && string(b.Content) != "null" {
					if _, err := resultText(b.Content); err != nil {
						return fmt.Errorf("%s.content: %w", where, err)
					}
				}
			default:
				return fmt.Errorf("%s.type: %q is not a content block type the mock knows", where, b.Type)
			}
		}
		for id := range pending {
			if !answered[id] {
				return fmt.Errorf("messages.%d: the tool_use %q in the message before has no tool_result", i, id)
			}
		}
		pending = calls
	}
	if len(pending) > 0 {
		return errors.New("the last message has tool_use blocks that nothing answers; the conversation has to end with a user message")
	}
	if usedTools && len(r.Tools) == 0 {
		return errors.New("tools: requests with tool_use or tool_result blocks must define tools")
	}
	return nil
}

func (r *messagesRequest) validateTools() error {
	names := map[string]bool{}
	for i, t := range r.Tools {
		if !toolNamePattern.MatchString(t.Name) {
			return fmt.Errorf("tools.%d.name: %q is not a valid tool name", i, t.Name)
		}
		if names[t.Name] {
			return fmt.Errorf("tools.%d.name: %q is offered twice", i, t.Name)
		}
		names[t.Name] = true
		if t.InputSchema == nil || t.InputSchema["type"] != "object" {
			return fmt.Errorf("tools.%d.input_schema: required, and its type must be object", i)
		}
	}
	c := r.ToolChoice
	if c == nil {
		return nil
	}
	switch c.Type {
	case "auto", "any", "none":
		if c.Name != "" {
			return errors.New("tool_choice.name: only allowed with type tool")
		}
	case "tool":
		if !names[c.Name] {
			return fmt.Errorf("tool_choice.name: the tool %q was not offered", c.Name)
		}
	default:
		return fmt.Errorf("tool_choice.type: %q is not auto, any, tool or none", c.Type)
	}
	if len(r.Tools) == 0 {
		return errors.New("tool_choice: only allowed when tools are defined")
	}
	return nil
}

// resultText is the text of a tool result, whose content is a string or a list of text blocks.
func resultText(raw json.RawMessage) (string, error) {
	bs, err := blocksOf(raw)
	if err != nil {
		return "", err
	}
	var out []string
	for _, b := range bs {
		if b.Type != "text" {
			return "", errors.New("only text blocks are supported in a tool result")
		}
		out = append(out, b.Text)
	}
	return strings.Join(out, " "), nil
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

	req := request{Model: in.Model, Messages: in.plainMessages(), Stream: in.Stream, MaxTokens: in.MaxTokens}
	var words []string
	var finish string
	if result, ok := in.lastToolResult(); ok {
		words, finish = m.limitWords(req, fmt.Sprintf("Mock answer from %s after the tool returned: %s", m.name, result))
	} else if tool, ok := in.toolToCall(); ok {
		m.callToolMessages(w, r, f, in, req, tool)
		return
	} else {
		words, finish = m.reply(req)
	}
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
