package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
	"github.com/sungwoonpk/llm-gateway/internal/mock"
	"github.com/sungwoonpk/llm-gateway/internal/provider"
	"github.com/sungwoonpk/llm-gateway/internal/router"
)

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// chain is a gateway with two providers behind one alias: mock1 speaks the OpenAI protocol, mock2 the Anthropic one,
// so a fallback from the first to the second also exercises the translation.
type chain struct {
	*harness
	m1, m2 *mock.Mock
	clock  *testClock
}

const mock2Key = "mock2-secret"

func newChain(t *testing.T, f1, f2 mock.Faults) *chain {
	t.Helper()
	return newChainWith(t, f1, f2, mock2Key)
}

func newChainWith(t *testing.T, f1, f2 mock.Faults, gatewayKeyForMock2 string) *chain {
	t.Helper()
	m1 := mock.New(mock.Options{Name: "mock1", Faults: f1})
	m2 := mock.New(mock.Options{Name: "mock2", Faults: f2, APIKey: mock2Key})
	s1, s2 := httptest.NewServer(m1), httptest.NewServer(m2)
	t.Cleanup(s1.Close)
	t.Cleanup(s2.Close)
	providers := map[string]chat.Provider{
		"mock1": provider.NewOpenAI(provider.OpenAIOptions{Name: "mock1", BaseURL: s1.URL + "/v1", RequestTimeout: 2 * time.Second, StreamIdleTimeout: 2 * time.Second}),
		"mock2": provider.NewAnthropic(provider.AnthropicOptions{Name: "mock2", BaseURL: s2.URL, APIKey: gatewayKeyForMock2, RequestTimeout: 2 * time.Second, StreamIdleTimeout: 2 * time.Second}),
	}
	cfg := parseConfig(1<<20, `[
		{"alias": "resilient", "targets": [{"provider": "mock1", "model": "gpt-main"}, {"provider": "mock2", "model": "claude-backup"}]},
		{"alias": "claude-only", "targets": [{"provider": "mock2", "model": "claude-backup"}]},
		{"alias": "cheap", "targets": [{"provider": "mock1", "model": "gpt-small"}]}
	]`, `[{"name": "mock1", "base_url": "http://127.0.0.1:1"}, {"name": "mock2", "type": "anthropic", "base_url": "http://127.0.0.1:1"}]`)
	clock := &testClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	return &chain{harness: fromConfig(t, cfg, providers, nil, router.WithClock(clock.Now)), m1: m1, m2: m2, clock: clock}
}

const (
	askResilient    = `{"model":"resilient","messages":[{"role":"user","content":"what is a gateway"}]}`
	streamResilient = `{"model":"resilient","stream":true,"messages":[{"role":"user","content":"what is a gateway"}]}`
)

var down = mock.Faults{ErrorRate: 1, ErrorStatus: 503}

func TestFailoverAnswersFromTheNextProvider(t *testing.T) {
	c := newChain(t, down, mock.Faults{})
	resp := c.chat(keyA, askResilient)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, readAll(t, resp.Body))
	}
	if resp.Header.Get("X-Gateway-Provider") != "mock2" || resp.Header.Get("X-Gateway-Attempts") != "3" {
		t.Fatalf("headers %v", resp.Header)
	}
	var v struct {
		Object  string `json:"object"`
		Model   string `json:"model"`
		Choices []struct {
			Message      struct{ Role, Content string } `json:"message"`
			FinishReason string                         `json:"finish_reason"`
		} `json:"choices"`
		Usage chat.Usage `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	if v.Object != "chat.completion" || v.Model != "claude-backup" || v.Choices[0].FinishReason != "stop" || v.Usage.TotalTokens == 0 {
		t.Fatalf("the Anthropic answer should arrive in the OpenAI shape: %+v", v)
	}
	if !strings.Contains(v.Choices[0].Message.Content, "Mock answer from mock2") {
		t.Fatalf("%q", v.Choices[0].Message.Content)
	}
	if c.m1.Stats().Requests != 2 || c.m2.Stats().Served != 1 {
		t.Fatalf("m1 %+v, m2 %+v: the first provider gets its retry before the second is asked", c.m1.Stats(), c.m2.Stats())
	}
	waitForLogLines(t, c.harness, 1)
	logs := c.logs.String()
	for _, want := range []string{`"provider":"mock2"`, `"fallback":true`, `"attempts":["mock1:http_503","mock1:http_503","mock2:ok"]`} {
		if !strings.Contains(logs, want) {
			t.Fatalf("the log lacks %s:\n%s", want, logs)
		}
	}
}

func TestFailoverForAStreamIsInvisibleToTheClient(t *testing.T) {
	c := newChain(t, down, mock.Faults{})
	resp := c.chat(keyA, streamResilient)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "mock2" || resp.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("status %d, headers %v", resp.StatusCode, resp.Header)
	}
	ev := events(t, resp.Body)
	if len(ev) < 4 || ev[len(ev)-1] != "[DONE]" {
		t.Fatalf("events %v", ev)
	}
	var text strings.Builder
	for _, e := range ev[:len(ev)-1] {
		if strings.Contains(e, `"usage"`) {
			t.Fatalf("the client did not ask for usage: %s", e)
		}
		var chunk struct {
			Object  string `json:"object"`
			Choices []struct {
				Delta struct{ Content string } `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(e), &chunk); err != nil || chunk.Object != "chat.completion.chunk" || len(chunk.Choices) != 1 {
			t.Fatalf("%s (%v): the Anthropic events must arrive as OpenAI chunks", e, err)
		}
		text.WriteString(chunk.Choices[0].Delta.Content)
	}
	if !strings.HasPrefix(text.String(), "Mock answer from mock2") {
		t.Fatalf("text %q", text.String())
	}
}

func TestAStreamThatBreaksAfterItStartedIsNotMovedToAnotherProvider(t *testing.T) {
	c := newChain(t, mock.Faults{CutStreamAfter: 2}, mock.Faults{})
	resp := c.chat(keyA, streamResilient)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "mock1" {
		t.Fatalf("status %d, headers %v", resp.StatusCode, resp.Header)
	}
	ev := events(t, resp.Body)
	var e apiError
	if last := ev[len(ev)-1]; last == "[DONE]" || json.Unmarshal([]byte(last), &e) != nil || e.Error.Code == "" {
		t.Fatalf("the stream should end with an error event: %v", ev)
	}
	if c.m2.Stats().Requests != 0 {
		t.Fatal("two different answers must never be spliced together")
	}
}

func TestTheBreakerStopsCallingADeadProviderAndLetsItBackIn(t *testing.T) {
	c := newChain(t, mock.Faults{ErrorRate: 1, ErrorStatus: 500}, mock.Faults{})
	for i := 0; i < 3; i++ { // five failures in a row open the breaker: 2 + 2 + 1
		if resp := c.chat(keyA, askResilient); resp.StatusCode != 200 {
			t.Fatalf("request %d: %d", i, resp.StatusCode)
		}
	}
	if got := c.m1.Stats().Requests; got != 5 {
		t.Fatalf("mock1 saw %d requests, want 5", got)
	}
	if st := c.harness.gwRouter(t).Status()["mock1"]; st.State != router.Open {
		t.Fatalf("%+v", st)
	}

	resp := c.chat(keyA, askResilient)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "mock2" || resp.Header.Get("X-Gateway-Attempts") != "1" {
		t.Fatalf("status %d, headers %v: a provider that was skipped is not an attempt", resp.StatusCode, resp.Header)
	}
	if got := c.m1.Stats().Requests; got != 5 {
		t.Fatalf("an open breaker must keep the dead provider out of the path, it saw %d", got)
	}

	c.m1.SetFaults(mock.Faults{})
	c.clock.Advance(31 * time.Second)
	resp = c.chat(keyA, askResilient)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "mock1" || resp.Header.Get("X-Gateway-Attempts") != "1" {
		t.Fatalf("the provider is back and should be tried first again: status %d, headers %v", resp.StatusCode, resp.Header)
	}
	if st := c.harness.gwRouter(t).Status()["mock1"]; st.State != router.Closed {
		t.Fatalf("%+v", st)
	}
	waitForLogLines(t, c.harness, 5)
	logs := c.logs.String()
	for _, want := range []string{`"from":"closed","to":"open"`, `"from":"open","to":"half-open"`, `"from":"half-open","to":"closed"`} {
		if !strings.Contains(logs, want) {
			t.Fatalf("the log lacks %s:\n%s", want, logs)
		}
	}
}

func TestEveryProviderDown(t *testing.T) {
	c := newChain(t, mock.Faults{ErrorRate: 1, ErrorStatus: 500}, mock.Faults{ErrorRate: 1, ErrorStatus: 502})
	resp := c.chat(keyA, askResilient)
	if resp.StatusCode != 502 || errorOf(t, resp).Error.Code != "upstream_error" || resp.Header.Get("X-Gateway-Attempts") != "4" {
		t.Fatalf("status %d, attempts %q", resp.StatusCode, resp.Header.Get("X-Gateway-Attempts"))
	}
	for i := 0; i < 2; i++ {
		c.chat(keyA, askResilient)
	}
	r1, r2 := c.m1.Stats().Requests, c.m2.Stats().Requests

	resp = c.chat(keyA, askResilient)
	e := errorOf(t, resp)
	if resp.StatusCode != 503 || e.Error.Code != "all_providers_unavailable" {
		t.Fatalf("with every breaker open the answer is 503, got %d %+v", resp.StatusCode, e)
	}
	if ra := resp.Header.Get("Retry-After"); ra != "30" {
		t.Fatalf("Retry-After %q: tell the client when the breakers will let a test through", ra)
	}
	if c.m1.Stats().Requests != r1 || c.m2.Stats().Requests != r2 {
		t.Fatal("nothing should have been called")
	}
}

func TestUnsupportedFeaturesGetTheirOwnAnswer(t *testing.T) {
	jsonMode := `,"response_format":{"type":"json_object"}}`
	body := strings.Replace(askResilient, `}]}`, `}]`, 1) + jsonMode
	claudeOnly := strings.Replace(body, "resilient", "claude-only", 1)

	c := newChain(t, mock.Faults{}, mock.Faults{})
	resp := c.chat(keyA, claudeOnly)
	if resp.StatusCode != 400 || errorOf(t, resp).Error.Code != "unsupported_by_provider" {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if c.m2.Stats().Requests != 0 {
		t.Fatal("a request that cannot be translated must not reach the provider")
	}

	// With the OpenAI provider healthy, the same request is simply answered by it.
	if resp := c.chat(keyA, body); resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "mock1" {
		t.Fatalf("status %d, headers %v", resp.StatusCode, resp.Header)
	}

	// With it down, the honest answer is that it is down, not that the backup lacks a feature.
	c = newChain(t, down, mock.Faults{})
	resp = c.chat(keyA, body)
	if resp.StatusCode != 502 || errorOf(t, resp).Error.Code != "upstream_error" {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestClientErrorsAreNotRetriedOrFailedOver(t *testing.T) {
	c := newChain(t, mock.Faults{ErrorRate: 1, ErrorStatus: 400}, mock.Faults{})
	resp := c.chat(keyA, askResilient)
	if resp.StatusCode != 400 || errorOf(t, resp).Error.Code != "upstream_rejected_request" {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if c.m1.Stats().Requests != 1 || c.m2.Stats().Requests != 0 {
		t.Fatalf("m1 %+v m2 %+v: another provider would say the same", c.m1.Stats(), c.m2.Stats())
	}
}

func TestRateLimitedProviderIsLeftAtOnce(t *testing.T) {
	c := newChain(t, mock.Faults{ErrorRate: 1, ErrorStatus: 429, RetryAfterSeconds: 1}, mock.Faults{})
	resp := c.chat(keyA, askResilient)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "mock2" || resp.Header.Get("X-Gateway-Attempts") != "2" {
		t.Fatalf("status %d, headers %v", resp.StatusCode, resp.Header)
	}
	if c.m1.Stats().Requests != 1 {
		t.Fatalf("a rate-limited provider should not be asked again: %d requests", c.m1.Stats().Requests)
	}
}

func TestEachProviderUsesItsOwnCredential(t *testing.T) {
	c := newChainWith(t, down, mock.Faults{}, "the-wrong-key")
	resp := c.chat(keyA, askResilient)
	if e := errorOf(t, resp); resp.StatusCode != 502 || e.Error.Code != "upstream_auth_failed" {
		t.Fatalf("status %d %+v", resp.StatusCode, e)
	}
	if strings.Contains(c.logs.String(), "the-wrong-key") || strings.Contains(c.logs.String(), mock2Key) {
		t.Fatal("a provider credential reached the log")
	}
	if good := newChain(t, down, mock.Faults{}); good.chat(keyA, askResilient).StatusCode != 200 {
		t.Fatal("the right credential should work")
	}
}

func TestModelListHidesTheProviders(t *testing.T) {
	c := newChain(t, mock.Faults{}, mock.Faults{})
	resp := c.do(http.MethodGet, "/v1/models", keyA, "")
	var v struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, d := range v.Data {
		ids = append(ids, d.ID)
		if d.OwnedBy != "llm-gateway" {
			t.Fatalf("%+v: which providers stand behind a model is not the client's business", d)
		}
	}
	if strings.Join(ids, ",") != "cheap,claude-only,resilient" {
		t.Fatalf("%v", ids)
	}
}

const weatherTool = `{"type":"function","function":{"name":"get_weather","description":"Weather in a city","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}}`

type toolAnswer struct {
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
	Usage chat.Usage `json:"usage"`
}

func readToolAnswer(t *testing.T, resp *http.Response) toolAnswer {
	t.Helper()
	body := readAll(t, resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	var a toolAnswer
	if err := json.Unmarshal([]byte(body), &a); err != nil {
		t.Fatalf("%v: %s", err, body)
	}
	return a
}

func TestAToolConversationFailsOverToAnAnthropicProviderAndGoesOn(t *testing.T) {
	c := newChain(t, down, mock.Faults{})
	ask := `{"model":"resilient","tools":[` + weatherTool + `],"messages":[{"role":"user","content":"weather in Seoul"}]}`

	resp := c.chat(keyA, ask)
	if resp.Header.Get("X-Gateway-Provider") != "mock2" {
		t.Fatalf("headers %v", resp.Header)
	}
	a := readToolAnswer(t, resp)
	msg := a.Choices[0].Message
	if a.Choices[0].FinishReason != "tool_calls" || len(msg.ToolCalls) != 1 || msg.ToolCalls[0].Function.Name != "get_weather" || msg.ToolCalls[0].Type != "function" {
		t.Fatalf("the call should arrive as an OpenAI tool call: %+v", a)
	}
	if !strings.Contains(msg.ToolCalls[0].Function.Arguments, `"city":"weather in Seoul"`) || a.Usage.TotalTokens == 0 {
		t.Fatalf("%+v", a)
	}

	// The client runs the tool and sends the result back, as OpenAI's protocol says. The answer comes in words.
	call := msg.ToolCalls[0]
	follow := `{"model":"resilient","tools":[` + weatherTool + `],"messages":[{"role":"user","content":"weather in Seoul"},
	  {"role":"assistant","content":null,"tool_calls":[{"id":"` + call.ID + `","type":"function","function":{"name":"get_weather","arguments":` + quote(call.Function.Arguments) + `}}]},
	  {"role":"tool","tool_call_id":"` + call.ID + `","content":"sunny, 21 degrees"}]}`
	resp = c.chat(keyA, follow)
	a = readToolAnswer(t, resp)
	if a.Choices[0].FinishReason != "stop" || a.Choices[0].Message.Content == nil || !strings.Contains(*a.Choices[0].Message.Content, "after the tool returned: sunny, 21 degrees") {
		t.Fatalf("%+v", a)
	}
	if got := c.m2.Stats().Served; got != 2 {
		t.Fatalf("the backup answered %d times", got)
	}
}

func quote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestAToolCallThatIsStreamedFailsOverToo(t *testing.T) {
	c := newChain(t, down, mock.Faults{})
	ask := `{"model":"resilient","stream":true,"stream_options":{"include_usage":true},"tools":[` + weatherTool + `],"messages":[{"role":"user","content":"weather in Seoul"}]}`
	resp := c.chat(keyA, ask)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "mock2" {
		t.Fatalf("status %d, headers %v", resp.StatusCode, resp.Header)
	}
	ev := events(t, resp.Body)
	if ev[len(ev)-1] != "[DONE]" {
		t.Fatalf("events %v", ev)
	}
	var args strings.Builder
	var name, finish string
	var usage bool
	for _, e := range ev[:len(ev)-1] {
		var ch struct {
			Choices []struct {
				Delta struct {
					ToolCalls []struct {
						Index    int `json:"index"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *chat.Usage `json:"usage"`
		}
		if err := json.Unmarshal([]byte(e), &ch); err != nil {
			t.Fatalf("%s: %v", e, err)
		}
		usage = usage || ch.Usage != nil
		for _, c := range ch.Choices {
			if c.FinishReason != nil {
				finish = *c.FinishReason
			}
			for _, tc := range c.Delta.ToolCalls {
				if tc.Function.Name != "" {
					name = tc.Function.Name
				}
				args.WriteString(tc.Function.Arguments)
			}
		}
	}
	if name != "get_weather" || finish != "tool_calls" || !usage || !strings.Contains(args.String(), `"city":"weather in Seoul"`) {
		t.Fatalf("name %q finish %q usage %v args %q", name, finish, usage, args.String())
	}
}

func TestAToolRequestAnsweredByAnOpenAIProviderIsPassedOnAsItIs(t *testing.T) {
	c := newChain(t, mock.Faults{}, mock.Faults{})
	resp := c.chat(keyA, `{"model":"resilient","tools":[`+weatherTool+`],"messages":[{"role":"user","content":"weather in Seoul"}]}`)
	if resp.Header.Get("X-Gateway-Provider") != "mock1" {
		t.Fatalf("headers %v", resp.Header)
	}
	a := readToolAnswer(t, resp)
	if a.Choices[0].FinishReason != "tool_calls" || len(a.Choices[0].Message.ToolCalls) != 1 || !strings.HasPrefix(a.Choices[0].Message.ToolCalls[0].ID, "call_") {
		t.Fatalf("%+v", a)
	}
	if c.m2.Stats().Requests != 0 {
		t.Fatal("the backup should not have been asked")
	}
}

func TestToolCallsAndResultsAreRefusedByTheBackupWhenTheyCannotBeExpressed(t *testing.T) {
	// A conversation with calls in it and no tools beside it: Anthropic would refuse it, so the translation does not
	// send it, and the client is told what is wrong with the request, not that the backup failed.
	c := newChain(t, mock.Faults{}, mock.Faults{})
	body := `{"model":"claude-only","messages":[{"role":"user","content":"x"},
	  {"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"f","arguments":"{}"}}]},
	  {"role":"tool","tool_call_id":"c1","content":"ok"}]}`
	resp := c.chat(keyA, body)
	if resp.StatusCode != 400 || errorOf(t, resp).Error.Code != "unsupported_by_provider" || c.m2.Stats().Requests != 0 {
		t.Fatalf("status %d", resp.StatusCode)
	}
}
