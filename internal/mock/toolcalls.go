package mock

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"
)

// validateTools refuses what the real API would: a tool with no usable name, a tool_choice that names a tool that was
// not offered, a result with no call to answer.
func (r *request) validateTools() error {
	names := map[string]bool{}
	for i, t := range r.Tools {
		if t.Type != "function" {
			return fmt.Errorf("tools.%d.type: must be function", i)
		}
		if !toolNamePattern.MatchString(t.Function.Name) {
			return fmt.Errorf("tools.%d.function.name: %q is not a valid tool name", i, t.Function.Name)
		}
		if names[t.Function.Name] {
			return fmt.Errorf("tools.%d.function.name: %q is offered twice", i, t.Function.Name)
		}
		names[t.Function.Name] = true
	}
	if forced := r.forcedTool(); forced != "" && !names[forced] {
		return fmt.Errorf("tool_choice: the tool %q was not offered", forced)
	}
	if len(r.Tools) == 0 && len(r.ToolChoice) > 0 && string(r.ToolChoice) != "null" && string(r.ToolChoice) != `"none"` {
		return errors.New("tool_choice: only allowed when tools are offered")
	}
	for i, m := range r.Messages {
		if m.Role == "tool" && m.ToolCallID == "" {
			return fmt.Errorf("messages.%d.tool_call_id: required for a tool message", i)
		}
	}
	return nil
}

// forcedTool is the tool a tool_choice names, or "".
func (r *request) forcedTool() string {
	var c struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	_ = json.Unmarshal(r.ToolChoice, &c) // a string such as "auto" does not fit, and names nothing
	return c.Function.Name
}

// toolToCall is the tool the mock calls in answer to r, if it calls one: when tools are offered, the request does not
// say "none", and the last message is not already the result of a call.
func (r *request) toolToCall() (toolSpec, bool) {
	if len(r.Tools) == 0 || string(r.ToolChoice) == `"none"` {
		return toolSpec{}, false
	}
	if n := len(r.Messages); n > 0 && r.Messages[n-1].Role == "tool" {
		return toolSpec{}, false
	}
	specs := make([]toolSpec, len(r.Tools))
	for i, t := range r.Tools {
		specs[i] = toolSpec{Name: t.Function.Name, Schema: t.Function.Parameters}
	}
	return chooseTool(specs, r.forcedTool())
}

// callTool answers with a call of the tool: arguments in one piece, or streamed in fragments.
func (m *Mock) callTool(w http.ResponseWriter, r *http.Request, f Faults, req request, tool toolSpec) {
	args, completion := argumentsText(exampleArguments(tool.Schema, lastUserText(req)))
	usage := usageOf(req, completion)
	seq := m.seq.Add(1)
	id := fmt.Sprintf("chatcmpl-%s-%d", m.name, seq)
	call := toolCallID("call", tool.Name, seq)
	created := time.Now().Unix()
	m.served.Add(1)

	if !req.Stream {
		writeJSON(w, http.StatusOK, map[string]any{
			"id": id, "object": "chat.completion", "created": created, "model": req.Model,
			"choices": []any{map[string]any{
				"index": 0,
				"message": map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
					"id": call, "type": "function", "function": map[string]any{"name": tool.Name, "arguments": args},
				}}},
				"finish_reason": "tool_calls",
			}},
			"usage": usage,
		})
		return
	}

	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	send := func(delta map[string]any, finish any) bool {
		return m.sendChunk(w, rc, map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": req.Model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		})
	}
	piece := func(args string) map[string]any {
		return map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"arguments": args}}}}
	}
	if !send(map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
		"index": 0, "id": call, "type": "function", "function": map[string]any{"name": tool.Name, "arguments": ""},
	}}}, nil) {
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
		if !send(piece(part), nil) {
			return
		}
	}
	if f.CutStreamAfter > 0 && len(parts) >= f.CutStreamAfter {
		panic(http.ErrAbortHandler)
	}
	if !send(map[string]any{}, "tool_calls") {
		return
	}
	if req.StreamOptions.IncludeUsage {
		if !m.sendChunk(w, rc, map[string]any{
			"id": id, "object": "chat.completion.chunk", "created": created, "model": req.Model,
			"choices": []any{}, "usage": usage,
		}) {
			return
		}
	}
	_, _ = w.Write([]byte("data: [DONE]\n\n"))
	_ = rc.Flush()
}

func (m *Mock) sendChunk(w http.ResponseWriter, rc *http.ResponseController, v any) bool {
	b, err := json.Marshal(v)
	if err != nil {
		return false
	}
	if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
		return false
	}
	return rc.Flush() == nil
}
