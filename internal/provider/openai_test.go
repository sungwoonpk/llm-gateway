package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
	"github.com/sungwoonpk/llm-gateway/internal/mock"
)

func newProvider(t *testing.T, h http.Handler, opts ...func(*OpenAIOptions)) *OpenAI {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	o := OpenAIOptions{
		Name: "up", BaseURL: srv.URL + "/v1",
		RequestTimeout: 2 * time.Second, StreamIdleTimeout: 2 * time.Second,
	}
	for _, f := range opts {
		f(&o)
	}
	return NewOpenAI(o)
}

func request(t *testing.T, body string) *chat.Request {
	t.Helper()
	r, err := chat.ParseRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

const plain = `{"model":"alias","messages":[{"role":"user","content":"hello there"}]}`
const streamed = `{"model":"alias","stream":true,"messages":[{"role":"user","content":"hello there"}]}`

func asUpstream(t *testing.T, err error) *chat.UpstreamError {
	t.Helper()
	var ue *chat.UpstreamError
	if !errors.As(err, &ue) {
		t.Fatalf("expected an UpstreamError, got %T: %v", err, err)
	}
	return ue
}

func TestChat(t *testing.T) {
	p := newProvider(t, mock.New(mock.Options{Name: "m1", APIKey: "k"}), func(o *OpenAIOptions) { o.APIKey = "k" })
	resp, err := p.Chat(context.Background(), request(t, plain), "real-model")
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(resp.Body, &v); err != nil {
		t.Fatal(err)
	}
	if v.Model != "real-model" {
		t.Fatalf("the upstream saw model %q, want the upstream's own name", v.Model)
	}
	if resp.Usage == nil || resp.Usage.PromptTokens != 2 || resp.Usage.TotalTokens != resp.Usage.PromptTokens+resp.Usage.CompletionTokens {
		t.Fatalf("usage = %+v", resp.Usage)
	}
	if p.Name() != "up" {
		t.Fatal(p.Name())
	}
}

func TestChatSendsTheKeyOnlyWhenConfigured(t *testing.T) {
	var got string
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Authorization")
		io.WriteString(w, `{"choices":[]}`)
	})
	if _, err := newProvider(t, h).Chat(context.Background(), request(t, plain), "m"); err != nil {
		t.Fatal(err)
	}
	if got != "" {
		t.Fatalf("an Authorization header was sent without a key: %q", got)
	}
}

func TestChatErrorsKeepStatusBodyAndRetryAfter(t *testing.T) {
	p := newProvider(t, mock.New(mock.Options{Faults: mock.Faults{ErrorRate: 1, ErrorStatus: 429, RetryAfterSeconds: 3}}))
	_, err := p.Chat(context.Background(), request(t, plain), "m")
	ue := asUpstream(t, err)
	if ue.Status != 429 || ue.RetryAfter != 3*time.Second || ue.Provider != "up" {
		t.Fatalf("%+v", ue)
	}
	if !strings.Contains(chat.Message(ue.Body), "injected failure") {
		t.Fatalf("body = %s", ue.Body)
	}
}

func TestChatTransportError(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	p := NewOpenAI(OpenAIOptions{Name: "up", BaseURL: url, RequestTimeout: time.Second, StreamIdleTimeout: time.Second})
	_, err := p.Chat(context.Background(), request(t, plain), "m")
	if ue := asUpstream(t, err); ue.Status != 0 || ue.Err == nil {
		t.Fatalf("%+v", ue)
	}
}

func TestChatTimeout(t *testing.T) {
	p := newProvider(t, mock.New(mock.Options{Faults: mock.Faults{Hang: true}}), func(o *OpenAIOptions) { o.RequestTimeout = 100 * time.Millisecond })
	start := time.Now()
	_, err := p.Chat(context.Background(), request(t, plain), "m")
	if !chat.IsTimeout(err) {
		t.Fatalf("expected a timeout, got %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("took %s", d)
	}
}

func TestChatCallerCancelStopsTheCall(t *testing.T) {
	p := newProvider(t, mock.New(mock.Options{Faults: mock.Faults{Hang: true}}))
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	_, err := p.Chat(ctx, request(t, plain), "m")
	if err == nil || ctx.Err() == nil {
		t.Fatalf("err = %v, ctx = %v", err, ctx.Err())
	}
}

func TestChatRejectsAnswersThatAreNotJSON(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "<html>captive portal</html>") })
	_, err := newProvider(t, h).Chat(context.Background(), request(t, plain), "m")
	if ue := asUpstream(t, err); ue.Status != 0 || !strings.Contains(ue.Error(), "not JSON") {
		t.Fatalf("%v", err)
	}
}

func TestChatAnswerWithoutUsage(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{"choices":[]}`) })
	resp, err := newProvider(t, h).Chat(context.Background(), request(t, plain), "m")
	if err != nil || resp.Usage != nil {
		t.Fatalf("%+v %v", resp, err)
	}
}

func drain(t *testing.T, s chat.Stream) (chunks []chat.Chunk, err error) {
	t.Helper()
	for {
		c, err := s.Recv()
		if errors.Is(err, io.EOF) {
			return chunks, nil
		}
		if err != nil {
			return chunks, err
		}
		chunks = append(chunks, c)
	}
}

func TestStream(t *testing.T) {
	p := newProvider(t, mock.New(mock.Options{Name: "m1"}))
	s, err := p.Stream(context.Background(), request(t, streamed), "real")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	chunks, err := drain(t, s)
	if err != nil {
		t.Fatal(err)
	}
	last := chunks[len(chunks)-1]
	if !last.UsageOnly || last.Usage == nil || last.Usage.TotalTokens == 0 {
		t.Fatalf("the gateway always asks for usage, so the last chunk should carry it: %+v", last)
	}
	for _, c := range chunks[:len(chunks)-1] {
		if c.Usage != nil || c.UsageOnly {
			t.Fatalf("usage on a content chunk: %s", c.Data)
		}
	}
	if _, err := s.Recv(); !errors.Is(err, io.EOF) {
		t.Fatalf("Recv after the end should stay at EOF, got %v", err)
	}
}

func TestStreamHTTPErrorComesBeforeAnyChunk(t *testing.T) {
	p := newProvider(t, mock.New(mock.Options{Faults: mock.Faults{ErrorRate: 1, ErrorStatus: 503}}))
	_, err := p.Stream(context.Background(), request(t, streamed), "m")
	if ue := asUpstream(t, err); ue.Status != 503 {
		t.Fatalf("%+v", ue)
	}
}

func TestStreamCutEarlyIsAnError(t *testing.T) {
	p := newProvider(t, mock.New(mock.Options{Faults: mock.Faults{CutStreamAfter: 2}}))
	s, err := p.Stream(context.Background(), request(t, streamed), "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	chunks, err := drain(t, s)
	if err == nil {
		t.Fatal("a cut stream must not look like a finished one")
	}
	if len(chunks) != 3 { // the role chunk and two words
		t.Fatalf("got %d chunks before the cut", len(chunks))
	}
}

func TestStreamIdleTimeout(t *testing.T) {
	p := newProvider(t,
		mock.New(mock.Options{Faults: mock.Faults{ChunkDelayMs: 400}}),
		func(o *OpenAIOptions) { o.StreamIdleTimeout = 100 * time.Millisecond })
	s, err := p.Stream(context.Background(), request(t, streamed), "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Now()
	_, err = drain(t, s)
	if !errors.Is(err, chat.ErrStreamIdle) || !chat.IsTimeout(err) {
		t.Fatalf("expected an idle timeout, got %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("took %s", d)
	}
}

func TestStreamIdleTimerDoesNotFireWhileChunksFlow(t *testing.T) {
	// Each pause is shorter than the idle limit, and the whole answer takes longer than it.
	p := newProvider(t,
		mock.New(mock.Options{Faults: mock.Faults{ChunkDelayMs: 40}}),
		func(o *OpenAIOptions) { o.StreamIdleTimeout = 200 * time.Millisecond })
	s, err := p.Stream(context.Background(), request(t, `{"model":"a","stream":true,"max_tokens":12,"messages":[{"role":"user","content":"x"}]}`), "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	start := time.Now()
	if _, err := drain(t, s); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 200*time.Millisecond {
		t.Fatalf("the test did not outlast the idle limit (%s)", d)
	}
}

func TestStreamCallerCancel(t *testing.T) {
	p := newProvider(t, mock.New(mock.Options{Faults: mock.Faults{ChunkDelayMs: 300}}))
	ctx, cancel := context.WithCancel(context.Background())
	s, err := p.Stream(ctx, request(t, streamed), "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Recv(); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := s.Recv(); err == nil || errors.Is(err, chat.ErrStreamIdle) {
		t.Fatalf("expected a cancellation error, got %v", err)
	}
}

// sse serves a fixed stream body, so the parser can be tested on shapes the mock never produces.
func sse(body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, body)
	})
}

func TestSSEParsing(t *testing.T) {
	cases := map[string]struct {
		body string
		want []string
		err  string
	}{
		"plain": {"data: {\"a\":1}\n\ndata: {\"a\":2}\n\ndata: [DONE]\n\n", []string{`{"a":1}`, `{"a":2}`}, ""},
		"crlf":  {"data: {\"a\":1}\r\n\r\ndata: [DONE]\r\n\r\n", []string{`{"a":1}`}, ""},
		"comments and other fields": {
			": keep-alive\n\nevent: message\nid: 7\nretry: 100\ndata: {\"a\":1}\n\ndata: [DONE]\n\n", []string{`{"a":1}`}, ""},
		"no space after the colon":  {"data:{\"a\":1}\n\ndata:[DONE]\n\n", []string{`{"a":1}`}, ""},
		"multi-line data":           {"data: {\"a\":\ndata: 1}\n\ndata: [DONE]\n\n", []string{"{\"a\":\n1}"}, ""},
		"extra blank lines":         {"\n\ndata: {\"a\":1}\n\n\n\ndata: [DONE]\n\n", []string{`{"a":1}`}, ""},
		"nothing after done":        {"data: [DONE]\n\ndata: {\"late\":1}\n\n", nil, ""},
		"no DONE":                   {"data: {\"a\":1}\n\n", []string{`{"a":1}`}, "before it was finished"},
		"empty body":                {"", nil, "before it was finished"},
		"unfinished last event":     {"data: {\"a\":1}\n\ndata: {\"b\":2}", []string{`{"a":1}`}, "before it was finished"},
		"error event":               {"data: {\"error\":{\"message\":\"overloaded\"}}\n\n", nil, "overloaded"},
		"error event after content": {"data: {\"a\":1}\n\ndata: {\"error\":{\"message\":\"boom\"}}\n\n", []string{`{"a":1}`}, "boom"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := newProvider(t, sse(tc.body))
			s, err := p.Stream(context.Background(), request(t, streamed), "m")
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			chunks, err := drain(t, s)
			var got []string
			for _, c := range chunks {
				got = append(got, string(c.Data))
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("events = %q, want %q", got, tc.want)
			}
			switch {
			case tc.err == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
				t.Fatalf("error = %v, want one containing %q", err, tc.err)
			}
		})
	}
}

func TestSSEOversizedEvent(t *testing.T) {
	p := newProvider(t, sse("data: "+strings.Repeat("x", maxEventBytes+10)+"\n\n"))
	s, err := p.Stream(context.Background(), request(t, streamed), "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Recv(); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("got %v", err)
	}
}

func TestSSELongLineBelowTheLimitIsRead(t *testing.T) {
	big := strings.Repeat("y", 200<<10) // more than the reader's buffer
	p := newProvider(t, sse(`data: {"text":"`+big+"\"}\n\ndata: [DONE]\n\n"))
	s, err := p.Stream(context.Background(), request(t, streamed), "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, err := s.Recv()
	if err != nil || len(c.Data) != len(big)+len(`{"text":""}`) {
		t.Fatalf("len=%d err=%v", len(c.Data), err)
	}
}

func TestUsageOnAContentChunkIsNotUsageOnly(t *testing.T) {
	body := `data: {"choices":[{"delta":{"content":"hi"}}],"usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}` + "\n\ndata: [DONE]\n\n"
	s, err := newProvider(t, sse(body)).Stream(context.Background(), request(t, streamed), "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, err := s.Recv()
	if err != nil || c.Usage == nil || c.Usage.TotalTokens != 3 || c.UsageOnly {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestNullUsageIsIgnored(t *testing.T) {
	body := `data: {"choices":[{"delta":{"content":"hi"}}],"usage":null}` + "\n\ndata: [DONE]\n\n"
	s, err := newProvider(t, sse(body)).Stream(context.Background(), request(t, streamed), "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if c, err := s.Recv(); err != nil || c.Usage != nil {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestParseRetryAfter(t *testing.T) {
	future := time.Now().Add(30 * time.Second).UTC().Format(http.TimeFormat)
	past := time.Now().Add(-time.Hour).UTC().Format(http.TimeFormat)
	for in, check := range map[string]func(time.Duration) bool{
		"":     func(d time.Duration) bool { return d == 0 },
		"5":    func(d time.Duration) bool { return d == 5*time.Second },
		"-5":   func(d time.Duration) bool { return d == 0 },
		"soon": func(d time.Duration) bool { return d == 0 },
		future: func(d time.Duration) bool { return d > 20*time.Second && d <= 30*time.Second },
		past:   func(d time.Duration) bool { return d == 0 },
	} {
		if d := parseRetryAfter(in); !check(d) {
			t.Errorf("parseRetryAfter(%q) = %s", in, d)
		}
	}
}

func TestStreamRequestsUsageAndSendsSSEAccept(t *testing.T) {
	var accept string
	var body map[string]json.RawMessage
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accept = r.Header.Get("Accept")
		_ = json.NewDecoder(r.Body).Decode(&body)
		io.WriteString(w, "data: [DONE]\n\n")
	})
	s, err := newProvider(t, h).Stream(context.Background(), request(t, streamed), "m")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	drain(t, s)
	if accept != "text/event-stream" || !strings.Contains(string(body["stream_options"]), `"include_usage":true`) {
		t.Fatalf("accept=%q stream_options=%s", accept, body["stream_options"])
	}
}

func TestChatRefusesAnAbsurdlyLargeAnswer(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := []byte(strings.Repeat("x", 1<<20))
		for i := 0; i < maxResponseBytes/len(chunk)+2; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	_, err := newProvider(t, h).Chat(context.Background(), request(t, plain), "m")
	if ue := asUpstream(t, err); ue.Status != 0 || !strings.Contains(ue.Error(), "larger than") {
		t.Fatalf("%v", err)
	}
}
