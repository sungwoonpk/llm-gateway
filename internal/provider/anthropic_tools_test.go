package provider

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
	"github.com/sungwoonpk/llm-gateway/internal/mock"
)

// anthropicJSON answers every request with one canned Messages answer.
func anthropicJSON(body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	})
}

func jsonEqual(t *testing.T, what, got, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal([]byte(got), &g); err != nil {
		t.Fatalf("%s: %q is not JSON: %v", what, got, err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("%s:\n got %s\nwant %s", what, got, want)
	}
}

const (
	weather  = `{"type":"function","function":{"name":"get_weather","description":"Weather in a city","strict":true,"parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"],"additionalProperties":false}}}`
	timeTool = `{"type":"function","function":{"name":"get_time"}}`
	oneUser  = `"messages":[{"role":"user","content":"x"}]`
)

func TestAnthropicToolsAreTranslated(t *testing.T) {
	c := &capture{}
	p := newAnthropic(t, c)
	if err := chatOnce(t, p, `{"model":"a",`+oneUser+`,"tools":[`+weather+`,`+timeTool+`]}`); err != nil {
		t.Fatal(err)
	}
	jsonEqual(t, "tools", c.field("tools"), `[
	  {"name":"get_weather","description":"Weather in a city","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"],"additionalProperties":false}},
	  {"name":"get_time","input_schema":{"type":"object"}}]`)
	if c.field("tool_choice") != "" {
		t.Fatalf("no tool_choice was asked for: %s", c.field("tool_choice"))
	}
}

func TestAnthropicToolChoiceAndParallelCalls(t *testing.T) {
	for _, tc := range []struct{ name, extra, want string }{
		{"auto", `"tool_choice":"auto"`, ``},
		{"required", `"tool_choice":"required"`, `{"type":"any"}`},
		{"none", `"tool_choice":"none"`, `{"type":"none"}`},
		{"a named tool", `"tool_choice":{"type":"function","function":{"name":"get_time"}}`, `{"type":"tool","name":"get_time"}`},
		{"no parallel calls, no choice", `"parallel_tool_calls":false`, `{"type":"auto","disable_parallel_tool_use":true}`},
		{"no parallel calls with auto", `"tool_choice":"auto","parallel_tool_calls":false`, `{"type":"auto","disable_parallel_tool_use":true}`},
		{"no parallel calls and required", `"tool_choice":"required","parallel_tool_calls":false`, `{"type":"any","disable_parallel_tool_use":true}`},
		{"no parallel calls and a named tool", `"tool_choice":{"type":"function","function":{"name":"get_time"}},"parallel_tool_calls":false`, `{"type":"tool","name":"get_time","disable_parallel_tool_use":true}`},
		{"parallel calls asked for", `"parallel_tool_calls":true`, ``},
		{"no parallel calls but no tool either", `"tool_choice":"none","parallel_tool_calls":false`, `{"type":"none"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &capture{}
			p := newAnthropic(t, c)
			if err := chatOnce(t, p, `{"model":"a",`+oneUser+`,"tools":[`+weather+`,`+timeTool+`],`+tc.extra+`}`); err != nil {
				t.Fatal(err)
			}
			if tc.want == "" {
				if c.field("tool_choice") != "" {
					t.Fatalf("expected no tool_choice, got %s", c.field("tool_choice"))
				}
				return
			}
			jsonEqual(t, "tool_choice", c.field("tool_choice"), tc.want)
		})
	}
	t.Run("parallel_tool_calls with no tools is nothing to say", func(t *testing.T) {
		c := &capture{}
		if err := chatOnce(t, newAnthropic(t, c), `{"model":"a",`+oneUser+`,"parallel_tool_calls":false}`); err != nil {
			t.Fatal(err)
		}
		if c.field("tool_choice") != "" || c.field("tools") != "" {
			t.Fatalf("%s %s", c.field("tool_choice"), c.field("tools"))
		}
	})
}

func TestAnthropicToolConversationIsTranslated(t *testing.T) {
	c := &capture{}
	p := newAnthropic(t, c)
	body := `{"model":"a","tools":[` + weather + `],"messages":[
	  {"role":"system","content":"be brief"},
	  {"role":"user","content":"weather in Seoul and Busan?"},
	  {"role":"assistant","content":"Let me check","tool_calls":[
	    {"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{\"city\": \"Seoul\"}"}},
	    {"id":"call_2","type":"function","function":{"name":"get_weather","arguments":"{\"city\":\"Busan\"}"}}]},
	  {"role":"tool","tool_call_id":"call_1","content":"sunny"},
	  {"role":"tool","tool_call_id":"call_2","content":[{"type":"text","text":"rainy"},{"type":"text","text":"windy"}]},
	  {"role":"user","content":"and tomorrow?"}]}`
	if err := chatOnce(t, p, body); err != nil {
		t.Fatal(err)
	}
	jsonEqual(t, "messages", c.field("messages"), `[
	  {"role":"user","content":"weather in Seoul and Busan?"},
	  {"role":"assistant","content":[
	    {"type":"text","text":"Let me check"},
	    {"type":"tool_use","id":"call_1","name":"get_weather","input":{"city":"Seoul"}},
	    {"type":"tool_use","id":"call_2","name":"get_weather","input":{"city":"Busan"}}]},
	  {"role":"user","content":[
	    {"type":"tool_result","tool_use_id":"call_1","content":"sunny"},
	    {"type":"tool_result","tool_use_id":"call_2","content":"rainy\nwindy"},
	    {"type":"text","text":"and tomorrow?"}]}]`)
	if c.field("system") != `"be brief"` {
		t.Fatalf("system %s", c.field("system"))
	}
}

func TestAnthropicACallThatIsOnlyACallAndHasNoArguments(t *testing.T) {
	c := &capture{}
	p := newAnthropic(t, c)
	body := `{"model":"a","tools":[` + timeTool + `],"messages":[
	  {"role":"user","content":"time?"},
	  {"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_time","arguments":""}}]},
	  {"role":"tool","tool_call_id":"call_1","content":""}]}`
	if err := chatOnce(t, p, body); err != nil {
		t.Fatal(err)
	}
	jsonEqual(t, "messages", c.field("messages"), `[
	  {"role":"user","content":"time?"},
	  {"role":"assistant","content":[{"type":"tool_use","id":"call_1","name":"get_time","input":{}}]},
	  {"role":"user","content":[{"type":"tool_result","tool_use_id":"call_1"}]}]`)
}

func TestAnthropicToolRequestsItCannotExpressAreRefused(t *testing.T) {
	tools := `"tools":[` + weather + `]`
	history := func(assistant, tool string) string {
		return `{"model":"a",` + tools + `,"messages":[{"role":"user","content":"x"},` + assistant + `,` + tool + `]}`
	}
	call := `{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]}`
	result := `{"role":"tool","tool_call_id":"c1","content":"ok"}`
	cases := map[string]string{
		"a tool that is not a function":     `{"model":"a",` + oneUser + `,"tools":[{"type":"custom","function":{"name":"f"}}]}`,
		"a tool name with a space":          `{"model":"a",` + oneUser + `,"tools":[{"type":"function","function":{"name":"get weather"}}]}`,
		"a tool with no name":               `{"model":"a",` + oneUser + `,"tools":[{"type":"function","function":{}}]}`,
		"a tool offered twice":              `{"model":"a",` + oneUser + `,"tools":[` + weather + `,` + weather + `]}`,
		"parameters that are not an object": `{"model":"a",` + oneUser + `,"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"string"}}}]}`,
		"parameters with no type":           `{"model":"a",` + oneUser + `,"tools":[{"type":"function","function":{"name":"f","parameters":{"properties":{}}}}]}`,
		"parameters that are not a schema":  `{"model":"a",` + oneUser + `,"tools":[{"type":"function","function":{"name":"f","parameters":"x"}}]}`,
		"tools that are not a list":         `{"model":"a",` + oneUser + `,"tools":{"a":1}}`,
		"tool_choice with no tools":         `{"model":"a",` + oneUser + `,"tool_choice":"required"}`,
		"tool_choice naming another tool":   `{"model":"a",` + oneUser + `,` + tools + `,"tool_choice":{"type":"function","function":{"name":"get_time"}}}`,
		"tool_choice of an unknown kind":    `{"model":"a",` + oneUser + `,` + tools + `,"tool_choice":"sometimes"}`,
		"tool_choice allowing some tools":   `{"model":"a",` + oneUser + `,` + tools + `,"tool_choice":{"type":"allowed_tools","allowed_tools":{}}}`,
		"tool_choice of a number":           `{"model":"a",` + oneUser + `,` + tools + `,"tool_choice":3}`,
		"arguments that are not JSON":       history(`{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"get_weather","arguments":"{city"}}]}`, result),
		"arguments that are not an object":  history(`{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"get_weather","arguments":"[1]"}}]}`, result),
		"arguments that are null":           history(`{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"get_weather","arguments":"null"}}]}`, result),
		"a call with no id":                 history(`{"role":"assistant","tool_calls":[{"type":"function","function":{"name":"get_weather","arguments":"{}"}}]}`, result),
		"a call id with a dot":              history(`{"role":"assistant","tool_calls":[{"id":"call.1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]}`, `{"role":"tool","tool_call_id":"call.1","content":"ok"}`),
		"a result id with a space":          history(call, `{"role":"tool","tool_call_id":"c 1","content":"ok"}`),
		"a call with no type":               history(`{"role":"assistant","tool_calls":[{"id":"c1","function":{"name":"get_weather","arguments":"{}"}}]}`, result),
		"a call with a bad name":            history(`{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"a b","arguments":"{}"}}]}`, result),
		"tool_calls that are not a list":    history(`{"role":"assistant","tool_calls":{"id":"c1"}}`, result),
		"a result with no tool_call_id":     history(call, `{"role":"tool","content":"ok"}`),
		"a result with an image":            history(call, `{"role":"tool","tool_call_id":"c1","content":[{"type":"image_url","image_url":{"url":"https://e.com/a.png"}}]}`),
		"tool_calls on a user message":      `{"model":"a",` + tools + `,"messages":[{"role":"user","content":"x","tool_calls":[{"id":"c1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]}]}`,
		"a tool_call_id on a user message":  `{"model":"a",` + tools + `,"messages":[{"role":"user","content":"x","tool_call_id":"c1"}]}`,
		"calls and results without tools":   `{"model":"a","messages":[{"role":"user","content":"x"},` + call + `,` + result + `]}`,
		"a legacy function call in history": history(`{"role":"assistant","content":null,"function_call":{"name":"get_weather","arguments":"{}"}}`, `{"role":"user","content":"x"}`),
		"a legacy function result":          history(call, `{"role":"function","name":"get_weather","content":"ok"}`),
		"legacy functions":                  `{"model":"a",` + oneUser + `,"functions":[{"name":"f"}]}`,
		"a legacy function_call":            `{"model":"a",` + oneUser + `,` + tools + `,"function_call":"auto"}`,
	}
	m := mock.New(mock.Options{})
	p := newAnthropic(t, m)
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			err := chatOnce(t, p, body)
			var ue *chat.UnsupportedError
			if !errors.As(err, &ue) || ue.Provider != "claude" {
				t.Fatalf("expected an UnsupportedError, got %T %v", err, err)
			}
			if _, err := p.Stream(context.Background(), request(t, body), "m"); !errors.As(err, &ue) {
				t.Fatalf("Stream should refuse too, got %v", err)
			}
		})
	}
	if n := m.Stats().Requests; n != 0 {
		t.Fatalf("a request that cannot be translated reached the provider %d times", n)
	}
}

func TestAnthropicAcceptsToolValuesThatAskForNothing(t *testing.T) {
	p := newAnthropic(t, mock.New(mock.Options{}))
	for _, extra := range []string{`"tools":[],"tool_choice":"none"`, `"tools":null`, `"tool_choice":null`, `"parallel_tool_calls":true`} {
		if err := chatOnce(t, p, `{"model":"a",`+oneUser+`,`+extra+`}`); err != nil {
			t.Fatalf("%s: %v", extra, err)
		}
	}
}

type toolCallsAnswer struct {
	Choices []struct {
		Message struct {
			Content   *string `json:"content"`
			ToolCalls []struct {
				ID       string `json:"id"`
				Type     string `json:"type"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
}

func decodeCalls(t *testing.T, body []byte) toolCallsAnswer {
	t.Helper()
	var a toolCallsAnswer
	if err := json.Unmarshal(body, &a); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return a
}

func TestAnthropicToolCallsGoThroughTheStrictMockAndBack(t *testing.T) {
	m := mock.New(mock.Options{Name: "beta"})
	p := newAnthropic(t, m)
	ask := `{"model":"a","tools":[` + weather + `,` + timeTool + `],"messages":[{"role":"user","content":"weather in Seoul"}]}`

	resp, err := p.Chat(context.Background(), request(t, ask), "claude-real")
	if err != nil {
		t.Fatal(err)
	}
	a := decodeCalls(t, resp.Body)
	msg := a.Choices[0].Message
	if a.Choices[0].FinishReason != "tool_calls" || len(msg.ToolCalls) != 1 || msg.Content == nil || *msg.Content != "Let me call get_weather." {
		t.Fatalf("%s", resp.Body)
	}
	call := msg.ToolCalls[0]
	if call.Type != "function" || call.Function.Name != "get_weather" || !strings.HasPrefix(call.ID, "toolu_") {
		t.Fatalf("%+v", call)
	}
	jsonEqual(t, "arguments", call.Function.Arguments, `{"city":"weather in Seoul"}`)
	if resp.Usage == nil || resp.Usage.CompletionTokens == 0 {
		t.Fatalf("usage %+v", resp.Usage)
	}

	// The conversation goes on with what came back, and the mock, which checks that every call has its result and
	// every result its call, accepts it.
	follow := `{"model":"a","tools":[` + weather + `],"messages":[{"role":"user","content":"weather in Seoul"},
	  {"role":"assistant","content":"Let me call get_weather.","tool_calls":[{"id":"` + call.ID + `","type":"function","function":{"name":"get_weather","arguments":` + mustQuote(call.Function.Arguments) + `}}]},
	  {"role":"tool","tool_call_id":"` + call.ID + `","content":"sunny, 21 degrees"}]}`
	resp, err = p.Chat(context.Background(), request(t, follow), "claude-real")
	if err != nil {
		t.Fatal(err)
	}
	a = decodeCalls(t, resp.Body)
	if a.Choices[0].FinishReason != "stop" || len(a.Choices[0].Message.ToolCalls) != 0 || a.Choices[0].Message.Content == nil ||
		!strings.Contains(*a.Choices[0].Message.Content, "after the tool returned: sunny, 21 degrees") {
		t.Fatalf("%s", resp.Body)
	}

	// With "none" the model answers in words.
	resp, err = p.Chat(context.Background(), request(t, strings.Replace(ask, `"messages"`, `"tool_choice":"none","messages"`, 1)), "claude-real")
	if err != nil {
		t.Fatal(err)
	}
	if a = decodeCalls(t, resp.Body); a.Choices[0].FinishReason != "stop" || len(a.Choices[0].Message.ToolCalls) != 0 {
		t.Fatalf("%s", resp.Body)
	}
}

func mustQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestAnthropicAnswerShapesWithToolCalls(t *testing.T) {
	answer := func(content string) *chat.Response {
		h := anthropicJSON(`{"id":"msg_1","model":"claude-x","content":` + content + `,"stop_reason":"tool_use","usage":{"input_tokens":3,"output_tokens":4}}`)
		p := newAnthropic(t, h)
		resp, err := p.Chat(context.Background(), request(t, plain), "m")
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	t.Run("only a call: the content is null", func(t *testing.T) {
		a := decodeCalls(t, answer(`[{"type":"tool_use","id":"toolu_1","name":"get_time","input":{}}]`).Body)
		m := a.Choices[0].Message
		if m.Content != nil || len(m.ToolCalls) != 1 || m.ToolCalls[0].Function.Arguments != "{}" || a.Choices[0].FinishReason != "tool_calls" {
			t.Fatalf("%+v", a.Choices[0])
		}
	})
	t.Run("no input at all is {}", func(t *testing.T) {
		a := decodeCalls(t, answer(`[{"type":"tool_use","id":"toolu_1","name":"get_time"}]`).Body)
		if got := a.Choices[0].Message.ToolCalls[0].Function.Arguments; got != "{}" {
			t.Fatalf("%q", got)
		}
	})
	t.Run("text and two calls in order, input compacted", func(t *testing.T) {
		a := decodeCalls(t, answer(`[{"type":"text","text":"Checking."},
		  {"type":"tool_use","id":"toolu_1","name":"get_weather","input":{ "city" : "Seoul" }},
		  {"type":"thinking","thinking":"hm"},
		  {"type":"tool_use","id":"toolu_2","name":"get_time","input":{}}]`).Body)
		m := a.Choices[0].Message
		if m.Content == nil || *m.Content != "Checking." || len(m.ToolCalls) != 2 {
			t.Fatalf("%+v", m)
		}
		if m.ToolCalls[0].ID != "toolu_1" || m.ToolCalls[0].Function.Arguments != `{"city":"Seoul"}` || m.ToolCalls[1].ID != "toolu_2" || m.ToolCalls[1].Function.Name != "get_time" {
			t.Fatalf("%+v", m.ToolCalls)
		}
	})
	t.Run("an answer with no calls has no tool_calls at all", func(t *testing.T) {
		resp := answer(`[{"type":"text","text":"hi"}]`)
		if strings.Contains(string(resp.Body), "tool_calls\":[") {
			t.Fatalf("%s", resp.Body)
		}
	})
}

type streamedTool struct {
	id, name, args string
}

// toolStream reads the chunks of a streamed answer: its text, its tool calls by index, how it finished.
func toolStream(t *testing.T, chunks []chat.Chunk) (text string, calls map[int]*streamedTool, finish string) {
	t.Helper()
	calls = map[int]*streamedTool{}
	var sb strings.Builder
	for _, c := range chunks {
		var v struct {
			Choices []struct {
				Delta struct {
					Content   *string `json:"content"`
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Type     string `json:"type"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(c.Data, &v); err != nil {
			t.Fatalf("%s: %v", c.Data, err)
		}
		for _, ch := range v.Choices {
			if ch.Delta.Content != nil {
				sb.WriteString(*ch.Delta.Content)
			}
			if ch.FinishReason != nil {
				finish = *ch.FinishReason
			}
			for _, tc := range ch.Delta.ToolCalls {
				call := calls[tc.Index]
				if call == nil {
					call = &streamedTool{}
					calls[tc.Index] = call
				}
				if tc.ID != "" {
					if call.id != "" {
						t.Fatalf("the id of call %d came twice", tc.Index)
					}
					if tc.Type != "function" || tc.Function.Name == "" {
						t.Fatalf("the first chunk of a call carries its type and name: %s", c.Data)
					}
					call.id, call.name = tc.ID, tc.Function.Name
				} else if tc.Function.Name != "" {
					t.Fatalf("a name after the first chunk of a call: %s", c.Data)
				}
				call.args += tc.Function.Arguments
			}
		}
	}
	return sb.String(), calls, finish
}

func TestAnthropicToolCallsStreamThroughTheMock(t *testing.T) {
	p := newAnthropic(t, mock.New(mock.Options{Name: "beta"}))
	body := `{"model":"a","stream":true,"tools":[` + weather + `],"messages":[{"role":"user","content":"weather in Seoul"}]}`
	s, err := p.Stream(context.Background(), request(t, body), "claude-real")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	chunks, err := drain(t, s)
	if err != nil {
		t.Fatal(err)
	}
	text, calls, finish := toolStream(t, chunks)
	if text != "Let me call get_weather." || finish != "tool_calls" || len(calls) != 1 {
		t.Fatalf("%q %q %v", text, finish, calls)
	}
	c := calls[0]
	if c.name != "get_weather" || !strings.HasPrefix(c.id, "toolu_") {
		t.Fatalf("%+v", c)
	}
	jsonEqual(t, "arguments assembled from the pieces", c.args, `{"city":"weather in Seoul"}`)
	pieces := 0
	for _, ch := range chunks {
		if strings.Contains(string(ch.Data), `"arguments":"`) && !strings.Contains(string(ch.Data), `"arguments":""`) {
			pieces++
		}
	}
	if pieces < 3 {
		t.Fatalf("the arguments should have arrived in pieces, got %d chunks with some", pieces)
	}
	if last := chunks[len(chunks)-1]; !last.UsageOnly || last.Usage == nil || last.Usage.CompletionTokens == 0 {
		t.Fatalf("usage %+v", last)
	}
}

func TestAnthropicToolStreamEvents(t *testing.T) {
	start := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_9\",\"model\":\"claude-x\",\"usage\":{\"input_tokens\":7,\"output_tokens\":1}}}"
	text := "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}"
	say := "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"Checking.\"}}"
	stop := func(i string) string {
		return "event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":" + i + "}"
	}
	tool := func(i, id, name string) string {
		return "event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":" + i + ",\"content_block\":{\"type\":\"tool_use\",\"id\":\"" + id + "\",\"name\":\"" + name + "\",\"input\":{}}}"
	}
	arg := func(i, part string) string {
		return "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":" + i + ",\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":" + mustQuote(part) + "}}"
	}
	end := "event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":9}}\n\nevent: message_stop\ndata: {\"type\":\"message_stop\"}"

	read := func(t *testing.T, events ...string) []chat.Chunk {
		t.Helper()
		p := newAnthropic(t, anthropicSSE(events...))
		s, err := p.Stream(context.Background(), request(t, streamed), "m")
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		chunks, err := drain(t, s)
		if err != nil {
			t.Fatal(err)
		}
		return chunks
	}

	t.Run("two calls are numbered from zero whatever blocks came first", func(t *testing.T) {
		chunks := read(t, start, text, say, stop("0"),
			tool("1", "toolu_a", "get_weather"), arg("1", ""), arg("1", `{"ci`), arg("1", `ty":"Seoul"}`), stop("1"),
			tool("2", "toolu_b", "get_weather"), arg("2", `{"city":`), arg("2", `"Busan"}`), stop("2"), end)
		said, calls, finish := toolStream(t, chunks)
		if said != "Checking." || finish != "tool_calls" || len(calls) != 2 {
			t.Fatalf("%q %q %+v", said, finish, calls)
		}
		if *calls[0] != (streamedTool{"toolu_a", "get_weather", `{"city":"Seoul"}`}) || *calls[1] != (streamedTool{"toolu_b", "get_weather", `{"city":"Busan"}`}) {
			t.Fatalf("%+v %+v", calls[0], calls[1])
		}
		for _, c := range chunks {
			if strings.Contains(string(c.Data), `"arguments":""`) && !strings.Contains(string(c.Data), `"id":"toolu_`) {
				t.Fatalf("an empty piece of arguments was forwarded: %s", c.Data)
			}
		}
	})

	t.Run("a call that never gets any input has {} for its arguments", func(t *testing.T) {
		chunks := read(t, start, tool("0", "toolu_a", "get_time"), arg("0", ""), stop("0"), end)
		_, calls, finish := toolStream(t, chunks)
		if finish != "tool_calls" || len(calls) != 1 || calls[0].args != "{}" {
			t.Fatalf("%q %+v", finish, calls[0])
		}
	})

	t.Run("a call that has input does not get {} on top of it", func(t *testing.T) {
		chunks := read(t, start, tool("0", "toolu_a", "get_time"), arg("0", `{"a":1}`), stop("0"), end)
		if _, calls, _ := toolStream(t, chunks); calls[0].args != `{"a":1}` {
			t.Fatalf("%q", calls[0].args)
		}
	})

	t.Run("a call at index zero is not mistaken for a text block that stops", func(t *testing.T) {
		chunks := read(t, start, text, say, stop("0"), end)
		if _, calls, _ := toolStream(t, chunks); len(calls) != 0 {
			t.Fatalf("%+v", calls)
		}
		for _, c := range chunks {
			if strings.Contains(string(c.Data), `"tool_calls":[`) {
				t.Fatalf("%s", c.Data)
			}
		}
	})

	t.Run("input for a block that was never started is ignored", func(t *testing.T) {
		chunks := read(t, start, arg("3", `{"a":1}`), stop("3"), end)
		if _, calls, _ := toolStream(t, chunks); len(calls) != 0 {
			t.Fatalf("%+v", calls)
		}
	})
}
