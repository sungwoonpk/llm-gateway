package mock

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
)

const weatherSchema = `{"type":"object","properties":{"city":{"type":"string"},"days":{"type":"integer"},"metric":{"type":"boolean"},"note":{"type":"string"}},"required":["city","days","metric"]}`

const openaiTools = `"tools":[{"type":"function","function":{"name":"get_weather","description":"weather","parameters":` + weatherSchema + `}},{"type":"function","function":{"name":"get_time","parameters":{"type":"object","properties":{}}}}]`

const askTool = `{"model":"m","messages":[{"role":"user","content":"weather in Seoul"}],` + openaiTools

type openaiToolAnswer struct {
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
	Usage map[string]int `json:"usage"`
}

func decodeOpenAI(t *testing.T, resp interface{ Read([]byte) (int, error) }) openaiToolAnswer {
	t.Helper()
	var a openaiToolAnswer
	b, _ := io.ReadAll(resp)
	if err := json.Unmarshal(b, &a); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	return a
}

func TestOpenAIToolOfferedIsCalledWithArgumentsThatFitTheSchema(t *testing.T) {
	srv := httptest.NewServer(New(Options{Name: "alpha"}))
	defer srv.Close()
	resp := post(t, srv.URL+"/v1/chat/completions", askTool+`}`)
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	a := decodeOpenAI(t, resp.Body)
	c := a.Choices[0]
	if c.FinishReason != "tool_calls" || c.Message.Content != nil || len(c.Message.ToolCalls) != 1 {
		t.Fatalf("%+v", c)
	}
	call := c.Message.ToolCalls[0]
	if call.Type != "function" || call.Function.Name != "get_weather" || !strings.HasPrefix(call.ID, "call_") {
		t.Fatalf("%+v", call)
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(call.Function.Arguments), &args); err != nil {
		t.Fatal(err)
	}
	if args["city"] != "weather in Seoul" || args["days"] != float64(1) || args["metric"] != true {
		t.Fatalf("the required properties should be there with the right types: %v", args)
	}
	if _, extra := args["note"]; extra {
		t.Fatalf("an optional property was made up: %v", args)
	}
	if a.Usage["completion_tokens"] < 1 {
		t.Fatalf("%v", a.Usage)
	}
}

func TestOpenAIToolChoiceDecidesWhichToolIsCalledOrNone(t *testing.T) {
	srv := httptest.NewServer(New(Options{Name: "alpha"}))
	defer srv.Close()
	for _, tc := range []struct {
		choice, want string
	}{
		{`"auto"`, "get_weather"},
		{`"required"`, "get_weather"},
		{`{"type":"function","function":{"name":"get_time"}}`, "get_time"},
		{`"none"`, ""},
	} {
		a := decodeOpenAI(t, post(t, srv.URL+"/v1/chat/completions", askTool+`,"tool_choice":`+tc.choice+`}`).Body)
		m := a.Choices[0].Message
		got := ""
		if len(m.ToolCalls) > 0 {
			got = m.ToolCalls[0].Function.Name
		}
		if got != tc.want || (tc.want == "" && (m.Content == nil || !strings.HasPrefix(*m.Content, "Mock answer"))) {
			t.Fatalf("tool_choice %s: called %q, content %v", tc.choice, got, m.Content)
		}
	}
}

func TestOpenAIToolResultIsAnsweredInWords(t *testing.T) {
	srv := httptest.NewServer(New(Options{Name: "alpha"}))
	defer srv.Close()
	body := `{"model":"m","messages":[{"role":"user","content":"weather in Seoul"},
	  {"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"get_weather","arguments":"{}"}}]},
	  {"role":"tool","tool_call_id":"call_1","content":"sunny, 21 degrees"}],` + openaiTools + `}`
	a := decodeOpenAI(t, post(t, srv.URL+"/v1/chat/completions", body).Body)
	m := a.Choices[0].Message
	if len(m.ToolCalls) != 0 || m.Content == nil || !strings.Contains(*m.Content, "after the tool returned: sunny, 21 degrees") || a.Choices[0].FinishReason != "stop" {
		t.Fatalf("%+v %v", a.Choices[0], m.Content)
	}
}

func TestOpenAIToolsAreCheckedLikeTheRealAPI(t *testing.T) {
	srv := httptest.NewServer(New(Options{Name: "alpha"}))
	defer srv.Close()
	msgs := `"messages":[{"role":"user","content":"hi"}]`
	for name, body := range map[string]string{
		"a bad tool name":           `{"model":"m",` + msgs + `,"tools":[{"type":"function","function":{"name":"has space"}}]}`,
		"a tool offered twice":      `{"model":"m",` + msgs + `,"tools":[{"type":"function","function":{"name":"a"}},{"type":"function","function":{"name":"a"}}]}`,
		"a tool of another type":    `{"model":"m",` + msgs + `,"tools":[{"type":"retrieval","function":{"name":"a"}}]}`,
		"a forced tool not offered": `{"model":"m",` + msgs + `,"tools":[{"type":"function","function":{"name":"a"}}],"tool_choice":{"type":"function","function":{"name":"b"}}}`,
		"tool_choice without tools": `{"model":"m",` + msgs + `,"tool_choice":"required"}`,
		"a tool message with no id": `{"model":"m","messages":[{"role":"user","content":"hi"},{"role":"tool","content":"x"}]}`,
	} {
		if resp := post(t, srv.URL+"/v1/chat/completions", body); resp.StatusCode != 400 {
			t.Errorf("%s: status %d", name, resp.StatusCode)
		}
	}
	// "none" with no tools is what some clients send on every request.
	if resp := post(t, srv.URL+"/v1/chat/completions", `{"model":"m",`+msgs+`,"tool_choice":"none"}`); resp.StatusCode != 200 {
		t.Errorf("tool_choice none without tools: %d", resp.StatusCode)
	}
}

func TestOpenAIToolCallStreamsItsArgumentsInPieces(t *testing.T) {
	srv := httptest.NewServer(New(Options{Name: "alpha"}))
	defer srv.Close()
	resp := post(t, srv.URL+"/v1/chat/completions", askTool+`,"stream":true,"stream_options":{"include_usage":true}}`)
	var args strings.Builder
	var first map[string]any
	var finish string
	var sawUsage, done bool
	pieces := 0
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			done = true
			continue
		}
		var ch struct {
			Choices []struct {
				Delta struct {
					ToolCalls []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage map[string]int `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &ch); err != nil {
			t.Fatal(err)
		}
		if ch.Usage != nil {
			sawUsage = true
		}
		for _, c := range ch.Choices {
			if c.FinishReason != nil {
				finish = *c.FinishReason
			}
			for _, tc := range c.Delta.ToolCalls {
				if tc.Index != 0 {
					t.Fatalf("index %d", tc.Index)
				}
				if tc.ID != "" {
					first = map[string]any{"id": tc.ID, "name": tc.Function.Name}
				}
				if tc.Function.Arguments != "" {
					pieces++
				}
				args.WriteString(tc.Function.Arguments)
			}
		}
	}
	if first == nil || first["name"] != "get_weather" || finish != "tool_calls" || !sawUsage || !done {
		t.Fatalf("%v %q usage %v done %v", first, finish, sawUsage, done)
	}
	if pieces < 3 {
		t.Fatalf("the arguments should arrive in pieces, got %d", pieces)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(args.String()), &parsed); err != nil || parsed["city"] != "weather in Seoul" {
		t.Fatalf("%q %v", args.String(), err)
	}
}

// --- the Anthropic endpoint ---

const anthropicTools = `"tools":[{"name":"get_weather","description":"weather","input_schema":` + weatherSchema + `},{"name":"get_time","input_schema":{"type":"object","properties":{}}}]`

const askAnthropicTool = `{"model":"claude-x","max_tokens":100,"messages":[{"role":"user","content":"weather in Seoul"}],` + anthropicTools

func TestMessagesToolOfferedIsCalledAfterAShortSentence(t *testing.T) {
	srv := httptest.NewServer(New(Options{Name: "beta"}))
	defer srv.Close()
	resp := postMessages(t, srv.URL, askAnthropicTool+`}`)
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	var got struct {
		Content []struct {
			Type  string         `json:"type"`
			Text  string         `json:"text"`
			ID    string         `json:"id"`
			Name  string         `json:"name"`
			Input map[string]any `json:"input"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.StopReason != "tool_use" || len(got.Content) != 2 || got.Content[0].Type != "text" || got.Content[1].Type != "tool_use" {
		t.Fatalf("%+v", got)
	}
	tu := got.Content[1]
	if !strings.HasPrefix(tu.ID, "toolu_") || tu.Name != "get_weather" || tu.Input["city"] != "weather in Seoul" || tu.Input["days"] != float64(1) || tu.Input["metric"] != true {
		t.Fatalf("%+v", tu)
	}
}

func TestMessagesToolChoiceDecidesWhichToolIsCalledOrNone(t *testing.T) {
	srv := httptest.NewServer(New(Options{Name: "beta"}))
	defer srv.Close()
	for _, tc := range []struct{ choice, want string }{
		{`{"type":"auto"}`, "get_weather"},
		{`{"type":"any"}`, "get_weather"},
		{`{"type":"tool","name":"get_time"}`, "get_time"},
		{`{"type":"auto","disable_parallel_tool_use":true}`, "get_weather"},
		{`{"type":"none"}`, ""},
	} {
		resp := postMessages(t, srv.URL, askAnthropicTool+`,"tool_choice":`+tc.choice+`}`)
		var got struct {
			Content []struct {
				Type string `json:"type"`
				Name string `json:"name"`
			} `json:"content"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
			t.Fatal(err)
		}
		name := ""
		for _, c := range got.Content {
			if c.Type == "tool_use" {
				name = c.Name
			}
		}
		if resp.StatusCode != 200 || name != tc.want {
			t.Fatalf("tool_choice %s: %d, called %q", tc.choice, resp.StatusCode, name)
		}
	}
}

const toolRound = `{"role":"assistant","content":[{"type":"text","text":"Let me call it."},{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{"city":"Seoul"}}]}`

func conversation(parts ...string) string {
	return `{"model":"claude-x","max_tokens":100,"messages":[{"role":"user","content":"weather in Seoul"},` + strings.Join(parts, ",") + `],` + anthropicTools + `}`
}

func TestMessagesToolResultIsAnsweredInWords(t *testing.T) {
	srv := httptest.NewServer(New(Options{Name: "beta"}))
	defer srv.Close()
	for name, result := range map[string]string{
		"a string":    `"sunny, 21 degrees"`,
		"text blocks": `[{"type":"text","text":"sunny,"},{"type":"text","text":"21 degrees"}]`,
	} {
		resp := postMessages(t, srv.URL, conversation(toolRound, `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":`+result+`}]}`))
		b, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != 200 || !strings.Contains(string(b), "after the tool returned: sunny, 21 degrees") || !strings.Contains(string(b), `"stop_reason":"end_turn"`) {
			t.Fatalf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	// A result with a question after it is a user turn like any other: the result still comes first.
	resp := postMessages(t, srv.URL, conversation(toolRound, `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"},{"type":"text","text":"and tomorrow?"}]}`))
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
}

func TestMessagesRefusesWhatTheRealAPIRefusesAboutTools(t *testing.T) {
	srv := httptest.NewServer(New(Options{Name: "beta"}))
	defer srv.Close()
	user := `{"role":"user","content":"weather in Seoul"}`
	result := `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}`
	for name, body := range map[string]string{
		"the OpenAI field tool_calls on a message":   `{"model":"c","max_tokens":9,"messages":[{"role":"assistant","content":"x","tool_calls":[]},` + user + `]}`,
		"the OpenAI tool role":                       `{"model":"c","max_tokens":9,"messages":[` + user + `,{"role":"tool","content":"x"}]}`,
		"a tool without a schema":                    `{"model":"c","max_tokens":9,"messages":[` + user + `],"tools":[{"name":"a"}]}`,
		"a schema that is not an object":             `{"model":"c","max_tokens":9,"messages":[` + user + `],"tools":[{"name":"a","input_schema":{"type":"string"}}]}`,
		"the OpenAI wrapper around a tool":           `{"model":"c","max_tokens":9,"messages":[` + user + `],"tools":[{"type":"function","function":{"name":"a"}}]}`,
		"a bad tool name":                            `{"model":"c","max_tokens":9,"messages":[` + user + `],"tools":[{"name":"a b","input_schema":{"type":"object"}}]}`,
		"a tool offered twice":                       `{"model":"c","max_tokens":9,"messages":[` + user + `],"tools":[{"name":"a","input_schema":{"type":"object"}},{"name":"a","input_schema":{"type":"object"}}]}`,
		"tool_choice without tools":                  `{"model":"c","max_tokens":9,"messages":[` + user + `],"tool_choice":{"type":"auto"}}`,
		"tool_choice with a type of OpenAI":          `{"model":"c","max_tokens":9,"messages":[` + user + `],` + anthropicTools + `,"tool_choice":"required"}`,
		"tool_choice any with a name":                `{"model":"c","max_tokens":9,"messages":[` + user + `],` + anthropicTools + `,"tool_choice":{"type":"any","name":"get_time"}}`,
		"tool_choice naming a tool not offered":      `{"model":"c","max_tokens":9,"messages":[` + user + `],` + anthropicTools + `,"tool_choice":{"type":"tool","name":"nope"}}`,
		"tool blocks without tools":                  `{"model":"c","max_tokens":9,"messages":[` + user + `,` + toolRound + `,` + result + `]}`,
		"a call nothing answers":                     conversation(toolRound, `{"role":"user","content":"never mind"}`),
		"a call at the end of the conversation":      conversation(toolRound),
		"a result with no call before it":            conversation(`{"role":"assistant","content":"hello"}`, result),
		"a result for another call":                  conversation(toolRound, `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_9","content":"ok"}]}`),
		"a result after other content":               conversation(toolRound, `{"role":"user","content":[{"type":"text","text":"here"},{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}`),
		"a result answered twice":                    conversation(toolRound, `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"},{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}`),
		"tool_use in a user message":                 conversation(`{"role":"user","content":[{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}}]}`, result),
		"tool_result in an assistant message":        conversation(toolRound, `{"role":"assistant","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}`),
		"two calls with one id":                      conversation(`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"get_weather","input":{}},{"type":"tool_use","id":"toolu_1","name":"get_time","input":{}}]}`, result),
		"a call whose input is not an object":        conversation(`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"get_weather","input":"x"}]}`, result),
		"a call without an id":                       conversation(`{"role":"assistant","content":[{"type":"tool_use","name":"get_weather","input":{}}]}`, result),
		"an image in a tool result":                  conversation(toolRound, `{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":[{"type":"image"}]}]}`),
		"a content block of a kind it does not know": conversation(`{"role":"user","content":[{"type":"hologram"}]}`),
	} {
		if resp := postMessages(t, srv.URL, body); resp.StatusCode != 400 {
			b, _ := io.ReadAll(resp.Body)
			t.Errorf("%s: status %d: %s", name, resp.StatusCode, b)
		}
	}
}

func TestMessagesToolCallStreamsItsInputInPieces(t *testing.T) {
	srv := httptest.NewServer(New(Options{Name: "beta"}))
	defer srv.Close()
	resp := postMessages(t, srv.URL, askAnthropicTool+`,"stream":true}`)
	var names []string
	var input strings.Builder
	var starts []string
	var stop string
	pieces := 0
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		if v, ok := strings.CutPrefix(line, "event: "); ok {
			names = append(names, v)
		}
		data, ok := strings.CutPrefix(line, "data: ")
		if !ok {
			continue
		}
		var ev struct {
			Type         string `json:"type"`
			Index        int    `json:"index"`
			ContentBlock struct {
				Type string `json:"type"`
				ID   string `json:"id"`
				Name string `json:"name"`
			} `json:"content_block"`
			Delta struct {
				Type        string `json:"type"`
				PartialJSON string `json:"partial_json"`
				StopReason  string `json:"stop_reason"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			t.Fatal(err)
		}
		switch ev.Type {
		case "content_block_start":
			starts = append(starts, ev.ContentBlock.Type)
			if ev.ContentBlock.Type == "tool_use" && (ev.Index != 1 || ev.ContentBlock.Name != "get_weather" || !strings.HasPrefix(ev.ContentBlock.ID, "toolu_")) {
				t.Fatalf("%+v", ev)
			}
		case "content_block_delta":
			if ev.Delta.Type == "input_json_delta" {
				if ev.Index != 1 {
					t.Fatalf("index %d", ev.Index)
				}
				if ev.Delta.PartialJSON != "" {
					pieces++
				}
				input.WriteString(ev.Delta.PartialJSON)
			}
		case "message_delta":
			stop = ev.Delta.StopReason
		}
	}
	if strings.Join(starts, ",") != "text,tool_use" || stop != "tool_use" || names[len(names)-1] != "message_stop" {
		t.Fatalf("%v %q %v", starts, stop, names)
	}
	if pieces < 3 {
		t.Fatalf("the input should arrive in pieces, got %d", pieces)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(input.String()), &parsed); err != nil || parsed["city"] != "weather in Seoul" {
		t.Fatalf("%q %v", input.String(), err)
	}
}

func TestACutStreamOfAToolCallEndsWithoutItsEnd(t *testing.T) {
	srv := httptest.NewServer(New(Options{Name: "beta", Faults: Faults{CutStreamAfter: 2}}))
	defer srv.Close()
	resp := postMessages(t, srv.URL, askAnthropicTool+`,"stream":true}`)
	b, _ := io.ReadAll(resp.Body)
	if strings.Contains(string(b), "message_stop") || !strings.Contains(string(b), "input_json_delta") {
		t.Fatalf("%s", b)
	}
}
