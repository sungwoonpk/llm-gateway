package mock

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// plainMessages is the conversation as the OpenAI-shaped helpers of the mock read it: the role and the text.
func (r *messagesRequest) plainMessages() []message {
	out := make([]message, len(r.Messages))
	for i, m := range r.Messages {
		out[i] = message{Role: m.Role, Content: m.Content}
	}
	return out
}

// lastToolResult is the text of the results that the last message carries, when it carries any.
func (r *messagesRequest) lastToolResult() (string, bool) {
	if len(r.Messages) == 0 {
		return "", false
	}
	bs, _ := blocksOf(r.Messages[len(r.Messages)-1].Content)
	var texts []string
	found := false
	for _, b := range bs {
		if b.Type != "tool_result" {
			continue
		}
		found = true
		t, _ := resultText(b.Content)
		texts = append(texts, t)
	}
	return strings.Join(texts, " "), found
}

// toolToCall is the tool the mock calls, if it calls one: when tools are offered and the request does not say "none".
func (r *messagesRequest) toolToCall() (toolSpec, bool) {
	if len(r.Tools) == 0 || (r.ToolChoice != nil && r.ToolChoice.Type == "none") {
		return toolSpec{}, false
	}
	specs := make([]toolSpec, len(r.Tools))
	for i, t := range r.Tools {
		specs[i] = toolSpec{Name: t.Name, Schema: t.InputSchema}
	}
	forced := ""
	if r.ToolChoice != nil && r.ToolChoice.Type == "tool" {
		forced = r.ToolChoice.Name
	}
	return chooseTool(specs, forced)
}

// callToolMessages answers with a short sentence and then a tool_use block, which is what the real API does often
// enough that a translation has to cope with the tool call not being the first block. Streamed, the input arrives as
// fragments of JSON in input_json_delta events, the first of them empty.
func (m *Mock) callToolMessages(w http.ResponseWriter, r *http.Request, f Faults, in messagesRequest, req request, tool toolSpec) {
	args, completion := argumentsText(exampleArguments(tool.Schema, lastUserText(req)))
	usage := usageOf(req, completion+6)
	seq := m.seq.Add(1)
	id := fmt.Sprintf("msg_mock_%s_%d", m.name, seq)
	call := toolCallID("toolu", tool.Name, seq)
	lead := "Let me call " + tool.Name + "."
	m.served.Add(1)

	if !in.Stream {
		writeJSON(w, http.StatusOK, map[string]any{
			"id": id, "type": "message", "role": "assistant", "model": in.Model,
			"content": []any{
				map[string]any{"type": "text", "text": lead},
				map[string]any{"type": "tool_use", "id": call, "name": tool.Name, "input": json.RawMessage(args)},
			},
			"stop_reason": "tool_use", "stop_sequence": nil,
			"usage": map[string]int{"input_tokens": usage["prompt_tokens"], "output_tokens": usage["completion_tokens"]},
		})
		return
	}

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
	delta := func(index int, d map[string]any) bool {
		return send("content_block_delta", map[string]any{"type": "content_block_delta", "index": index, "delta": d})
	}
	ok := send("message_start", map[string]any{"type": "message_start", "message": map[string]any{
		"id": id, "type": "message", "role": "assistant", "model": in.Model, "content": []any{},
		"stop_reason": nil, "usage": map[string]int{"input_tokens": usage["prompt_tokens"], "output_tokens": 1},
	}}) &&
		send("content_block_start", map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}}) &&
		delta(0, map[string]any{"type": "text_delta", "text": lead}) &&
		send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0}) &&
		send("content_block_start", map[string]any{"type": "content_block_start", "index": 1, "content_block": map[string]any{
			"type": "tool_use", "id": call, "name": tool.Name, "input": map[string]any{},
		}}) &&
		delta(1, map[string]any{"type": "input_json_delta", "partial_json": ""})
	if !ok {
		return
	}
	parts := fragments(args, 6)
	for i, part := range parts {
		if f.CutStreamAfter > 0 && i >= f.CutStreamAfter {
			panic(http.ErrAbortHandler)
		}
		if f.ChunkDelayMs > 0 && !sleep(r, time.Duration(f.ChunkDelayMs)*time.Millisecond) {
			return
		}
		if !delta(1, map[string]any{"type": "input_json_delta", "partial_json": part}) {
			return
		}
	}
	if f.CutStreamAfter > 0 && len(parts) >= f.CutStreamAfter {
		panic(http.ErrAbortHandler)
	}
	_ = send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 1}) &&
		send("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "tool_use", "stop_sequence": nil}, "usage": map[string]int{"output_tokens": usage["completion_tokens"]}}) &&
		send("message_stop", map[string]any{"type": "message_stop"})
}
