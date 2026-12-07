package mock

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// The mock calls a tool when it is offered one, so that tool calls can be tested end to end: through the gateway, over
// both protocols, streamed and not. It always calls one, the first it was offered or the one a tool_choice names,
// unless the request forbids it, and it answers in words once the result of the call is in the conversation. The
// arguments it makes up satisfy the tool's schema: the required properties, with values of the right type.

// toolNamePattern is what both real APIs accept as the name of a tool.
var toolNamePattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

// toolSpec is a tool a request offers, in the shape both protocols share once their wrappers are taken off.
type toolSpec struct {
	Name   string
	Schema map[string]any
}

// exampleArguments makes arguments that satisfy schema. The first required string is the question, so that a test can
// see what came through; the other values are fixed.
func exampleArguments(schema map[string]any, question string) map[string]any {
	props, _ := schema["properties"].(map[string]any)
	var required []string
	if l, ok := schema["required"].([]any); ok {
		for _, r := range l {
			if s, ok := r.(string); ok {
				required = append(required, s)
			}
		}
	}
	sort.Strings(required)
	out := map[string]any{}
	usedQuestion := false
	for _, name := range required {
		p, _ := props[name].(map[string]any)
		switch p["type"] {
		case "string":
			if !usedQuestion {
				out[name], usedQuestion = question, true
			} else {
				out[name] = "mock"
			}
		case "integer", "number":
			out[name] = 1
		case "boolean":
			out[name] = true
		case "array":
			out[name] = []any{}
		case "object":
			out[name] = map[string]any{}
		default:
			out[name] = nil
		}
	}
	return out
}

// chooseTool picks the tool the mock calls: the forced one if there is one, else the first.
func chooseTool(specs []toolSpec, forced string) (toolSpec, bool) {
	for _, s := range specs {
		if forced == "" || s.Name == forced {
			return s, true
		}
	}
	return toolSpec{}, false
}

// argumentsText is the arguments as the JSON text both protocols carry, and how many tokens the mock counts it as.
func argumentsText(args map[string]any) (string, int) {
	b, _ := json.Marshal(args)
	return string(b), max(1, (len(b)+3)/4)
}

// fragments cuts text into pieces of at most size bytes, as a stream of partial arguments is. A multi-byte character
// is never cut in two.
func fragments(text string, size int) []string {
	var out []string
	for len(text) > 0 {
		n := min(size, len(text))
		for n < len(text) && n > 0 && text[n]&0xC0 == 0x80 {
			n++
		}
		out = append(out, text[:n])
		text = text[n:]
	}
	return out
}

func toolCallID(prefix, name string, seq int64) string {
	return fmt.Sprintf("%s_mock_%s_%d", prefix, strings.ReplaceAll(name, "-", "_"), seq)
}
