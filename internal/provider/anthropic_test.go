package provider

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
	"github.com/sungwoonpk/llm-gateway/internal/mock"
)

func newAnthropic(t *testing.T, h http.Handler, opts ...func(*AnthropicOptions)) *Anthropic {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	o := AnthropicOptions{Name: "claude", BaseURL: srv.URL, RequestTimeout: 2 * time.Second, StreamIdleTimeout: 2 * time.Second}
	for _, f := range opts {
		f(&o)
	}
	return NewAnthropic(o)
}

// capture serves a canned Messages answer and remembers what it was sent.
type capture struct {
	mu      sync.Mutex
	headers http.Header
	body    map[string]json.RawMessage
}

func (c *capture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	c.headers = r.Header.Clone()
	c.body = nil
	_ = json.NewDecoder(r.Body).Decode(&c.body)
	c.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":1}}`)
}

func (c *capture) field(name string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return string(c.body[name])
}

func chatOnce(t *testing.T, p *Anthropic, body string) error {
	t.Helper()
	_, err := p.Chat(context.Background(), request(t, body), "claude-x")
	return err
}

func TestAnthropicChat(t *testing.T) {
	m := mock.New(mock.Options{Name: "beta", APIKey: "k"})
	p := newAnthropic(t, m, func(o *AnthropicOptions) { o.APIKey = "k" })
	resp, err := p.Chat(context.Background(), request(t, plain), "claude-real")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Index        int                            `json:"index"`
			Message      struct{ Role, Content string } `json:"message"`
			FinishReason string                         `json:"finish_reason"`
		} `json:"choices"`
		Usage chat.Usage `json:"usage"`
	}
	if err := json.Unmarshal(resp.Body, &v); err != nil {
		t.Fatal(err)
	}
	if v.Object != "chat.completion" || !strings.HasPrefix(v.ID, "chatcmpl-") || v.Model != "claude-real" {
		t.Fatalf("%+v", v)
	}
	c := v.Choices[0]
	if c.Message.Role != "assistant" || !strings.Contains(c.Message.Content, "hello there") || c.FinishReason != "stop" {
		t.Fatalf("%+v", c)
	}
	if v.Usage.PromptTokens != 2 || v.Usage.CompletionTokens == 0 || v.Usage.TotalTokens != v.Usage.PromptTokens+v.Usage.CompletionTokens {
		t.Fatalf("usage %+v", v.Usage)
	}
	if resp.Usage == nil || *resp.Usage != v.Usage {
		t.Fatalf("the usage on the response (%+v) differs from the body (%+v)", resp.Usage, v.Usage)
	}
}

func TestAnthropicHeaders(t *testing.T) {
	c := &capture{}
	p := newAnthropic(t, c, func(o *AnthropicOptions) { o.APIKey = "the-key" })
	if err := chatOnce(t, p, plain); err != nil {
		t.Fatal(err)
	}
	if c.headers.Get("x-api-key") != "the-key" || c.headers.Get("anthropic-version") != anthropicVersion {
		t.Fatalf("%v", c.headers)
	}
	if c.headers.Get("Authorization") != "" {
		t.Fatal("the OpenAI-style header must not be sent")
	}
	c2 := &capture{}
	if err := chatOnce(t, newAnthropic(t, c2), plain); err != nil {
		t.Fatal(err)
	}
	if c2.headers.Get("x-api-key") != "" {
		t.Fatal("an x-api-key was sent without a key")
	}
}

func TestAnthropicTranslation(t *testing.T) {
	cases := map[string]struct {
		body  string
		field string
		want  string
	}{
		"model is swapped":               {plain, "model", `"claude-x"`},
		"default max tokens":             {plain, "max_tokens", `4096`},
		"max_tokens is used":             {`{"model":"a","max_tokens":77,"messages":[{"role":"user","content":"x"}]}`, "max_tokens", `77`},
		"max_completion_tokens":          {`{"model":"a","max_completion_tokens":88,"messages":[{"role":"user","content":"x"}]}`, "max_tokens", `88`},
		"system messages move up":        {`{"model":"a","messages":[{"role":"system","content":"be brief"},{"role":"developer","content":"use plain words"},{"role":"user","content":"x"}]}`, "system", `"be brief\n\nuse plain words"`},
		"system parts":                   {`{"model":"a","messages":[{"role":"system","content":[{"type":"text","text":"one"},{"type":"text","text":"two"}]},{"role":"user","content":"x"}]}`, "system", `"one\n\ntwo"`},
		"messages without system":        {`{"model":"a","messages":[{"role":"system","content":"s"},{"role":"user","content":"x"},{"role":"assistant","content":"y"},{"role":"user","content":"z"}]}`, "messages", `[{"role":"user","content":"x"},{"role":"assistant","content":"y"},{"role":"user","content":"z"}]`},
		"empty messages are left out":    {`{"model":"a","messages":[{"role":"user","content":"x"},{"role":"assistant","content":""},{"role":"user","content":"z"}]}`, "messages", `[{"role":"user","content":"x"},{"role":"user","content":"z"}]`},
		"text parts stay parts":          {`{"model":"a","messages":[{"role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}]}`, "messages", `[{"role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b"}]}]`},
		"a single text part is a string": {`{"model":"a","messages":[{"role":"user","content":[{"type":"text","text":"a"}]}]}`, "messages", `[{"role":"user","content":"a"}]`},
		"temperature kept":               {`{"model":"a","temperature":0.4,"messages":[{"role":"user","content":"x"}]}`, "temperature", `0.4`},
		"temperature clamped to 1":       {`{"model":"a","temperature":1.8,"messages":[{"role":"user","content":"x"}]}`, "temperature", `1`},
		"top_p":                          {`{"model":"a","top_p":0.5,"messages":[{"role":"user","content":"x"}]}`, "top_p", `0.5`},
		"stop string":                    {`{"model":"a","stop":"END","messages":[{"role":"user","content":"x"}]}`, "stop_sequences", `["END"]`},
		"stop list":                      {`{"model":"a","stop":["A","B"],"messages":[{"role":"user","content":"x"}]}`, "stop_sequences", `["A","B"]`},
		"user becomes metadata":          {`{"model":"a","user":"u-42","messages":[{"role":"user","content":"x"}]}`, "metadata", `{"user_id":"u-42"}`},
		"stream":                         {`{"model":"a","stream":true,"messages":[{"role":"user","content":"x"}]}`, "stream", `true`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			body, err := toAnthropic("claude", request(t, tc.body), "claude-x", defaultMaxTokens)
			if err != nil {
				t.Fatal(err)
			}
			var got map[string]json.RawMessage
			if err := json.Unmarshal(body, &got); err != nil {
				t.Fatal(err)
			}
			if string(got[tc.field]) != tc.want {
				t.Fatalf("%s = %s, want %s\nfull body: %s", tc.field, got[tc.field], tc.want, body)
			}
		})
	}
}

func TestAnthropicDropsFieldsThatOnlyTuneTheAnswer(t *testing.T) {
	// The mock refuses unknown fields, as the real API does, so a 200 proves they were dropped.
	p := newAnthropic(t, mock.New(mock.Options{}))
	body := `{"model":"a","messages":[{"role":"user","content":"x"}],"presence_penalty":0.5,"frequency_penalty":0.5,"seed":7,"logit_bias":{"1":2},"store":true,"service_tier":"auto","stream_options":{"include_usage":true},"metadata":{"a":"b"},"vendor_extension":{"k":1}}`
	if err := chatOnce(t, p, body); err != nil {
		t.Fatal(err)
	}
}

func TestAnthropicRefusesWhatWouldChangeTheMeaning(t *testing.T) {
	user := `"messages":[{"role":"user","content":"x"}]`
	cases := map[string]string{
		"tools":                `{"model":"a",` + user + `,"tools":[{"type":"function","function":{"name":"f"}}]}`,
		"tool_choice":          `{"model":"a",` + user + `,"tool_choice":"auto"}`,
		"functions":            `{"model":"a",` + user + `,"functions":[{"name":"f"}]}`,
		"json mode":            `{"model":"a",` + user + `,"response_format":{"type":"json_object"}}`,
		"logprobs":             `{"model":"a",` + user + `,"logprobs":true}`,
		"n above one":          `{"model":"a",` + user + `,"n":2}`,
		"audio output":         `{"model":"a",` + user + `,"modalities":["text","audio"]}`,
		"tool result role":     `{"model":"a","messages":[{"role":"user","content":"x"},{"role":"tool","tool_call_id":"c1","content":"42"}]}`,
		"assistant tool calls": `{"model":"a","messages":[{"role":"user","content":"x"},{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function"}]}]}`,
		"plain http image":     `{"model":"a","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"http://example.com/a.png"}}]}]}`,
		"non-base64 data url":  `{"model":"a","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png,abc"}}]}]}`,
		"audio input part":     `{"model":"a","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{}}]}]}`,
		"unknown role":         `{"model":"a","messages":[{"role":"narrator","content":"x"}]}`,
		"only a system prompt": `{"model":"a","messages":[{"role":"system","content":"x"}]}`,
		"bad max_tokens":       `{"model":"a","max_tokens":-5,` + user + `}`,
		"bad temperature":      `{"model":"a","temperature":"hot",` + user + `}`,
		"bad stop":             `{"model":"a","stop":5,` + user + `}`,
		"image in assistant":   `{"model":"a","messages":[{"role":"user","content":"x"},{"role":"assistant","content":[{"type":"image_url","image_url":{"url":"https://e.com/a.png"}}]}]}`,
		"image in system":      `{"model":"a","messages":[{"role":"system","content":[{"type":"image_url","image_url":{"url":"https://e.com/a.png"}}]},{"role":"user","content":"x"}]}`,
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

func TestAnthropicAcceptsValuesThatAskForNothing(t *testing.T) {
	p := newAnthropic(t, mock.New(mock.Options{}))
	body := `{"model":"a","messages":[{"role":"user","content":"x"}],"logprobs":false,"tools":[],"response_format":{"type":"text"},"modalities":["text"],"tool_choice":"none","n":1,"parallel_tool_calls":null}`
	if err := chatOnce(t, p, body); err != nil {
		t.Fatal(err)
	}
}

func TestAnthropicImages(t *testing.T) {
	c := &capture{}
	p := newAnthropic(t, c)
	body := `{"model":"a","messages":[{"role":"user","content":[
		{"type":"text","text":"what is this?"},
		{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}},
		{"type":"image_url","image_url":{"url":"https://example.com/cat.jpg"}}]}]}`
	if err := chatOnce(t, p, body); err != nil {
		t.Fatal(err)
	}
	want := `[{"role":"user","content":[{"type":"text","text":"what is this?"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo="}},{"type":"image","source":{"type":"url","url":"https://example.com/cat.jpg"}}]}]`
	if got := c.field("messages"); got != want {
		t.Fatalf("messages = %s\nwant       %s", got, want)
	}
}

func TestAnthropicErrorsKeepStatusAndRetryAfter(t *testing.T) {
	p := newAnthropic(t, mock.New(mock.Options{Faults: mock.Faults{ErrorRate: 1, ErrorStatus: 429, RetryAfterSeconds: 4}}))
	ue := asUpstream(t, chatOnce(t, p, plain))
	if ue.Status != 429 || ue.RetryAfter != 4*time.Second || ue.Provider != "claude" {
		t.Fatalf("%+v", ue)
	}
	if !strings.Contains(chat.Message(ue.Body), "injected failure") {
		t.Fatalf("the message of an Anthropic error body was not found: %s", ue.Body)
	}
}

func TestAnthropicRejectsAnswersThatAreNotMessages(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "<html>nope</html>") })
	ue := asUpstream(t, chatOnce(t, newAnthropic(t, h), plain))
	if ue.Status != 0 || !strings.Contains(ue.Error(), "not a Messages answer") {
		t.Fatalf("%v", ue)
	}
}

func TestAnthropicTimeout(t *testing.T) {
	p := newAnthropic(t, mock.New(mock.Options{Faults: mock.Faults{Hang: true}}), func(o *AnthropicOptions) { o.RequestTimeout = 100 * time.Millisecond })
	if err := chatOnce(t, p, plain); !chat.IsTimeout(err) {
		t.Fatalf("expected a timeout, got %v", err)
	}
}

func TestFinishReasons(t *testing.T) {
	for in, want := range map[string]any{
		"": nil, "end_turn": "stop", "stop_sequence": "stop", "max_tokens": "length",
		"tool_use": "tool_calls", "refusal": "content_filter", "something_new": "stop",
	} {
		if got := finishReason(in); got != want {
			t.Errorf("finishReason(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestAnthropicStream(t *testing.T) {
	p := newAnthropic(t, mock.New(mock.Options{Name: "beta"}))
	s, err := p.Stream(context.Background(), request(t, streamed), "claude-real")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	chunks, err := drain(t, s)
	if err != nil {
		t.Fatal(err)
	}
	var text strings.Builder
	var finish any
	var sawRole bool
	for _, c := range chunks[:len(chunks)-1] {
		var v struct {
			ID      string `json:"id"`
			Object  string `json:"object"`
			Model   string `json:"model"`
			Choices []struct {
				Delta struct {
					Role    string `json:"role"`
					Content string `json:"content"`
				} `json:"delta"`
				FinishReason any `json:"finish_reason"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(c.Data, &v); err != nil {
			t.Fatalf("%s: %v", c.Data, err)
		}
		if v.Object != "chat.completion.chunk" || !strings.HasPrefix(v.ID, "chatcmpl-") || v.Model != "claude-real" || len(v.Choices) != 1 {
			t.Fatalf("%s", c.Data)
		}
		sawRole = sawRole || v.Choices[0].Delta.Role == "assistant"
		text.WriteString(v.Choices[0].Delta.Content)
		if v.Choices[0].FinishReason != nil {
			finish = v.Choices[0].FinishReason
		}
		if c.Usage != nil || c.UsageOnly {
			t.Fatalf("usage before the end: %s", c.Data)
		}
	}
	if !sawRole || finish != "stop" || !strings.HasPrefix(text.String(), "Mock answer from beta") || !strings.Contains(text.String(), "hello there") {
		t.Fatalf("role=%v finish=%v text=%q", sawRole, finish, text.String())
	}
	last := chunks[len(chunks)-1]
	if !last.UsageOnly || last.Usage == nil || last.Usage.PromptTokens != 2 || last.Usage.CompletionTokens == 0 {
		t.Fatalf("the usage chunk: %+v", last)
	}
	if !strings.Contains(string(last.Data), `"choices":[]`) {
		t.Fatalf("a usage-only chunk has no choices: %s", last.Data)
	}
}

func TestAnthropicStreamFailures(t *testing.T) {
	t.Run("http error before the stream", func(t *testing.T) {
		p := newAnthropic(t, mock.New(mock.Options{Faults: mock.Faults{ErrorRate: 1, ErrorStatus: 529}}))
		_, err := p.Stream(context.Background(), request(t, streamed), "m")
		if ue := asUpstream(t, err); ue.Status != 529 {
			t.Fatalf("%+v", ue)
		}
	})
	t.Run("cut before message_stop", func(t *testing.T) {
		p := newAnthropic(t, mock.New(mock.Options{Faults: mock.Faults{CutStreamAfter: 2}}))
		s, err := p.Stream(context.Background(), request(t, streamed), "m")
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		chunks, err := drain(t, s)
		if err == nil {
			t.Fatal("a cut stream must not look finished")
		}
		if len(chunks) != 3 { // the role chunk and two words
			t.Fatalf("%d chunks", len(chunks))
		}
	})
	t.Run("idle", func(t *testing.T) {
		p := newAnthropic(t, mock.New(mock.Options{Faults: mock.Faults{ChunkDelayMs: 400}}), func(o *AnthropicOptions) { o.StreamIdleTimeout = 100 * time.Millisecond })
		s, err := p.Stream(context.Background(), request(t, streamed), "m")
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if _, err := drain(t, s); !errors.Is(err, chat.ErrStreamIdle) {
			t.Fatalf("got %v", err)
		}
	})
}

func anthropicSSE(events ...string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range events {
			io.WriteString(w, e+"\n\n")
		}
	})
}

func TestAnthropicEventHandling(t *testing.T) {
	start := `event: message_start
data: {"type":"message_start","message":{"id":"msg_9","model":"claude-x","usage":{"input_tokens":11,"output_tokens":1}}}`
	delta := func(text string) string {
		return `event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"` + text + `"}}`
	}
	end := `event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}

event: message_stop
data: {"type":"message_stop"}`

	t.Run("unknown and ignorable events are skipped", func(t *testing.T) {
		p := newAnthropic(t, anthropicSSE(start,
			"event: ping\ndata: {\"type\":\"ping\"}",
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}",
			"event: from_the_future\ndata: {\"type\":\"holographic_delta\"}",
			"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"hmm\"}}",
			delta("Hel"), delta("lo"),
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}",
			end))
		s, err := p.Stream(context.Background(), request(t, streamed), "m")
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		chunks, err := drain(t, s)
		if err != nil {
			t.Fatal(err)
		}
		var text strings.Builder
		for _, c := range chunks {
			var v struct {
				Choices []struct{ Delta struct{ Content string } } `json:"choices"`
			}
			_ = json.Unmarshal(c.Data, &v)
			if len(v.Choices) > 0 {
				text.WriteString(v.Choices[0].Delta.Content)
			}
		}
		if text.String() != "Hello" {
			t.Fatalf("text %q", text.String())
		}
		last := chunks[len(chunks)-1]
		if last.Usage == nil || last.Usage.PromptTokens != 11 || last.Usage.CompletionTokens != 5 || last.Usage.TotalTokens != 16 {
			t.Fatalf("usage %+v: the input tokens come from message_start, the output tokens from message_delta", last.Usage)
		}
		if !strings.Contains(string(chunks[0].Data), `"id":"chatcmpl-9"`) {
			t.Fatalf("the id should come from message_start: %s", chunks[0].Data)
		}
	})

	errorEvent := func(typ string) string {
		return `event: error
data: {"type":"error","error":{"type":"` + typ + `","message":"boom"}}`
	}
	for typ, status := range map[string]int{
		"overloaded_error": 529, "rate_limit_error": 429, "api_error": 500, "invalid_request_error": 400,
		"authentication_error": 401, "permission_error": 403, "not_found_error": 404, "request_too_large": 413, "mystery": 500,
	} {
		t.Run("error event "+typ, func(t *testing.T) {
			p := newAnthropic(t, anthropicSSE(start, delta("Hi"), errorEvent(typ)))
			s, err := p.Stream(context.Background(), request(t, streamed), "m")
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			chunks, err := drain(t, s)
			ue := asUpstream(t, err)
			if ue.Status != status || chat.Message(ue.Body) != "boom" {
				t.Fatalf("%+v", ue)
			}
			if len(chunks) != 2 {
				t.Fatalf("the content before the error should have been delivered: %d chunks", len(chunks))
			}
		})
	}

	t.Run("event that is not JSON", func(t *testing.T) {
		p := newAnthropic(t, anthropicSSE("event: message_start\ndata: {nope"))
		s, err := p.Stream(context.Background(), request(t, streamed), "m")
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if _, err := s.Recv(); err == nil || !strings.Contains(err.Error(), "not JSON") {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("no message_stop is truncation", func(t *testing.T) {
		p := newAnthropic(t, anthropicSSE(start, delta("Hi")))
		s, err := p.Stream(context.Background(), request(t, streamed), "m")
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if _, err := drain(t, s); err == nil || !strings.Contains(err.Error(), "before it was finished") {
			t.Fatalf("got %v", err)
		}
	})
}

func TestAnthropicName(t *testing.T) {
	if got := newAnthropic(t, mock.New(mock.Options{})).Name(); got != "claude" {
		t.Fatal(got)
	}
}
