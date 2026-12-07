package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
)

// Tool calls. An OpenAI request offers tools as {"type": "function", "function": {name, description, parameters}} and
// the model answers with tool_calls whose arguments are a string of JSON; the conversation then carries the call in an
// assistant message and the result in a message with the role "tool". Anthropic offers {name, description,
// input_schema}, the model answers with a tool_use block whose input is an object, and the result goes in a
// tool_result block at the start of the next user message. docs/anthropic-translation.md has the whole table.

var (
	toolName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	// toolID is what Anthropic accepts as the id of a call. OpenAI's own ids (call_ and letters and digits) fit, so a
	// conversation that started with an OpenAI provider can go on with this one.
	toolID = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)
)

// addTools reads tools, tool_choice and parallel_tool_calls into out. Offering no tools, and a tool_choice of "none"
// beside none, are what some clients send on every request and ask for nothing.
func addTools(provider string, req *chat.Request, out *anthropicRequest) error {
	no := func(feature string) error { return &chat.UnsupportedError{Provider: provider, Feature: feature} }

	var offered []struct {
		Type     string `json:"type"`
		Function struct {
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
		} `json:"function"`
	}
	if raw, ok := req.Raw("tools"); ok && string(raw) != "null" {
		if json.Unmarshal(raw, &offered) != nil {
			return no("tools in a shape the translator cannot read")
		}
	}
	seen := map[string]bool{}
	for _, t := range offered {
		if t.Type != "function" {
			return no("tools of type " + fmt.Sprintf("%q", t.Type))
		}
		if !toolName.MatchString(t.Function.Name) {
			return no("a tool whose name is not 1 to 64 letters, digits, _ or -")
		}
		if seen[t.Function.Name] {
			return no("a tool offered twice")
		}
		seen[t.Function.Name] = true
		schema := t.Function.Parameters
		if len(bytes.TrimSpace(schema)) == 0 || string(schema) == "null" {
			schema = json.RawMessage(`{"type":"object"}`)
		}
		var head struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(schema, &head) != nil || head.Type != "object" {
			return no("a tool whose parameters are not a JSON schema of type object")
		}
		out.Tools = append(out.Tools, anthropicTool{Name: t.Function.Name, Description: t.Function.Description, InputSchema: schema})
	}

	var choice any
	if raw, ok := req.Raw("tool_choice"); ok {
		_ = json.Unmarshal(raw, &choice)
	}
	if len(out.Tools) == 0 {
		if choice != nil && choice != "none" {
			return no("tool_choice without tools")
		}
		return nil
	}
	switch c := choice.(type) {
	case nil:
		// Anthropic's default is the same as OpenAI's, so only a flag below can make it necessary to say so.
	case string:
		switch c {
		case "auto":
		case "required":
			out.ToolChoice = &anthropicChoice{Type: "any"}
		case "none":
			out.ToolChoice = &anthropicChoice{Type: "none"}
		default:
			return no("a tool_choice of " + fmt.Sprintf("%q", c))
		}
	case map[string]any:
		fn, _ := c["function"].(map[string]any)
		name, _ := fn["name"].(string)
		if c["type"] != "function" || !seen[name] {
			return no("a tool_choice that does not name one of the tools offered")
		}
		out.ToolChoice = &anthropicChoice{Type: "tool", Name: name}
	default:
		return no("a tool_choice in a shape the translator cannot read")
	}
	if raw, ok := req.Raw("parallel_tool_calls"); ok && string(raw) == "false" && (out.ToolChoice == nil || out.ToolChoice.Type != "none") {
		if out.ToolChoice == nil {
			out.ToolChoice = &anthropicChoice{Type: "auto"}
		}
		out.ToolChoice.DisableParallelToolUse = true
	}
	return nil
}

// toolUses turns the tool_calls of an assistant message into tool_use blocks.
func toolUses(provider string, raw json.RawMessage) ([]anthropicBlock, error) {
	no := func(feature string) error { return &chat.UnsupportedError{Provider: provider, Feature: feature} }
	var calls []struct {
		ID       string `json:"id"`
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &calls) != nil {
		return nil, no("tool_calls in a shape the translator cannot read")
	}
	var out []anthropicBlock
	for _, c := range calls {
		if c.Type != "function" || !toolID.MatchString(c.ID) || !toolName.MatchString(c.Function.Name) {
			return nil, no("a tool call with no id, no valid name, or a type other than function")
		}
		input := json.RawMessage(`{}`)
		if args := strings.TrimSpace(c.Function.Arguments); args != "" {
			var obj map[string]json.RawMessage
			if json.Unmarshal([]byte(args), &obj) != nil || obj == nil {
				return nil, no("tool call arguments that are not a JSON object")
			}
			input = json.RawMessage(args)
		}
		out = append(out, anthropicBlock{Type: "tool_use", ID: c.ID, Name: c.Function.Name, Input: input})
	}
	return out, nil
}

// toolResult turns a message with the role "tool" into a tool_result block. Its content is text, as a string or as
// text parts.
func toolResult(provider, callID string, raw json.RawMessage) (anthropicBlock, error) {
	no := func(feature string) error { return &chat.UnsupportedError{Provider: provider, Feature: feature} }
	if !toolID.MatchString(callID) {
		return anthropicBlock{}, no("a tool message whose tool_call_id is missing or has characters Anthropic does not accept in an id")
	}
	blocks, err := contentBlocks(provider, raw)
	if err != nil {
		return anthropicBlock{}, err
	}
	var texts []string
	for _, b := range blocks {
		if b.Type != "text" {
			return anthropicBlock{}, no("anything but text in a tool result")
		}
		texts = append(texts, b.Text)
	}
	return anthropicBlock{Type: "tool_result", ToolUseID: callID, Content: strings.Join(texts, "\n")}, nil
}
