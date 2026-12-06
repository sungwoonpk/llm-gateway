package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
	"github.com/sungwoonpk/llm-gateway/internal/config"
	"github.com/sungwoonpk/llm-gateway/internal/mock"
	"github.com/sungwoonpk/llm-gateway/internal/provider"
	"github.com/sungwoonpk/llm-gateway/internal/router"
)

const (
	keyA = "lgw-team-a-key"
	keyB = "lgw-team-b-key"
)

// harness is a gateway in front of one mock provider.
type harness struct {
	t       *testing.T
	gw      *httptest.Server
	gateway *Gateway
	mock    *mock.Mock
	logs    *syncBuffer
}

func (h *harness) gwRouter(t *testing.T) *router.Router { return h.gateway.Router() }

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type options struct {
	faults       mock.Faults
	providerKey  string // what the mock requires
	gatewayKey   string // what the gateway sends
	requestTO    time.Duration
	idleTO       time.Duration
	maxBodyBytes int64
}

func newHarness(t *testing.T, o options) *harness {
	t.Helper()
	m := mock.New(mock.Options{Name: "mock1", APIKey: o.providerKey, Faults: o.faults})
	up := httptest.NewServer(m)
	t.Cleanup(up.Close)
	if o.requestTO == 0 {
		o.requestTO = 2 * time.Second
	}
	if o.idleTO == 0 {
		o.idleTO = 2 * time.Second
	}
	if o.maxBodyBytes == 0 {
		o.maxBodyBytes = 1 << 20
	}
	p := provider.NewOpenAI(provider.OpenAIOptions{
		Name: "mock1", BaseURL: up.URL + "/v1", APIKey: o.gatewayKey,
		RequestTimeout: o.requestTO, StreamIdleTimeout: o.idleTO,
	})
	return fromProviders(t, o.maxBodyBytes, map[string]chat.Provider{"mock1": p}, m)
}

// testConfig is the configuration the tests run against, built the way a real one is: from JSON, through Parse, so that
// the defaults and the validation apply.
func testConfig(maxBody int64) *config.Config {
	return parseConfig(maxBody, `[
		{"alias": "smart", "targets": [{"provider": "mock1", "model": "upstream-large"}]},
		{"alias": "cheap", "targets": [{"provider": "mock1", "model": "upstream-small"}]}
	]`, `[{"name": "mock1", "base_url": "http://127.0.0.1:1"}]`)
}

func parseConfig(maxBody int64, models, providers string) *config.Config {
	raw := fmt.Sprintf(`{
		"max_body_bytes": %d,
		"providers": %s,
		"models": %s,
		"teams": [
			{"name": "team-a", "keys": [{"id": "a1", "sha256": %q}]},
			{"name": "team-b", "models": ["cheap"], "keys": [{"id": "b1", "sha256": %q}]}
		]
	}`, maxBody, providers, models, HashKey(keyA), HashKey(keyB))
	cfg, err := config.Parse([]byte(raw))
	if err != nil {
		panic(err)
	}
	return cfg
}

func noSleep(context.Context, time.Duration) error { return nil }

func fromProviders(t *testing.T, maxBody int64, providers map[string]chat.Provider, m *mock.Mock, opts ...router.Option) *harness {
	t.Helper()
	return fromConfig(t, testConfig(maxBody), providers, m, opts...)
}

func fromConfig(t *testing.T, cfg *config.Config, providers map[string]chat.Provider, m *mock.Mock, opts ...router.Option) *harness {
	t.Helper()
	logs := &syncBuffer{}
	// Retries wait for a real backoff in production. In tests the wait is skipped, so that they stay fast.
	opts = append([]router.Option{router.WithSleep(noSleep)}, opts...)
	gw, err := New(cfg, providers, slog.New(slog.NewJSONHandler(logs, nil)), opts...)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gw)
	t.Cleanup(srv.Close)
	return &harness{t: t, gw: srv, gateway: gw, mock: m, logs: logs}
}

func (h *harness) do(method, path, key, body string, headers ...string) *http.Response {
	h.t.Helper()
	req, err := http.NewRequest(method, h.gw.URL+path, strings.NewReader(body))
	if err != nil {
		h.t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { resp.Body.Close() })
	return resp
}

func (h *harness) chat(key, body string) *http.Response {
	h.t.Helper()
	return h.do(http.MethodPost, "/v1/chat/completions", key, body)
}

func readAll(t *testing.T, r io.Reader) string {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("reading the body: %v", err)
	}
	return string(b)
}

type apiError struct {
	Error struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	} `json:"error"`
}

func errorOf(t *testing.T, resp *http.Response) apiError {
	t.Helper()
	var e apiError
	if err := json.NewDecoder(resp.Body).Decode(&e); err != nil {
		t.Fatalf("the error body is not the expected JSON: %v", err)
	}
	return e
}

const (
	ask       = `{"model":"smart","messages":[{"role":"user","content":"what is a gateway"}]}`
	askStream = `{"model":"smart","stream":true,"messages":[{"role":"user","content":"what is a gateway"}]}`
)

func TestChatCompletion(t *testing.T) {
	h := newHarness(t, options{})
	resp := h.chat(keyA, ask)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d: %s", resp.StatusCode, readAll(t, resp.Body))
	}
	if resp.Header.Get("X-Gateway-Provider") != "mock1" || !strings.HasPrefix(resp.Header.Get("X-Request-Id"), "req_") {
		t.Fatalf("headers: %v", resp.Header)
	}
	var v struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct{ Content string } `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&v); err != nil {
		t.Fatal(err)
	}
	if v.Model != "upstream-large" {
		t.Fatalf("the alias was not swapped for the upstream model: %q", v.Model)
	}
	if !strings.Contains(v.Choices[0].Message.Content, "what is a gateway") {
		t.Fatalf("%+v", v)
	}
}

func TestAuthentication(t *testing.T) {
	h := newHarness(t, options{})
	cases := map[string][]string{
		"no header":      nil,
		"wrong key":      {"Authorization", "Bearer nope"},
		"not bearer":     {"Authorization", "Basic " + keyA},
		"empty bearer":   {"Authorization", "Bearer "},
		"key in a query": nil,
	}
	for name, hdr := range cases {
		t.Run(name, func(t *testing.T) {
			path := "/v1/chat/completions"
			if name == "key in a query" {
				path += "?api_key=" + keyA
			}
			resp := h.do(http.MethodPost, path, "", ask, hdr...)
			if resp.StatusCode != 401 || resp.Header.Get("WWW-Authenticate") == "" {
				t.Fatalf("status %d, headers %v", resp.StatusCode, resp.Header)
			}
			if e := errorOf(t, resp); e.Error.Code != "invalid_api_key" || e.Error.Type != "authentication_error" {
				t.Fatalf("%+v", e)
			}
		})
	}
	if n := h.mock.Stats().Requests; n != 0 {
		t.Fatalf("an unauthenticated request reached the provider %d times", n)
	}
	if resp := h.do(http.MethodGet, "/v1/models", "", ""); resp.StatusCode != 401 {
		t.Fatalf("/v1/models without a key: %d", resp.StatusCode)
	}
}

func TestTeamModelAllowList(t *testing.T) {
	h := newHarness(t, options{})
	if resp := h.chat(keyB, strings.Replace(ask, "smart", "cheap", 1)); resp.StatusCode != 200 {
		t.Fatalf("allowed model: %d", resp.StatusCode)
	}
	denied := h.chat(keyB, ask)
	missing := h.chat(keyB, strings.Replace(ask, "smart", "ghost", 1))
	if denied.StatusCode != 404 || missing.StatusCode != 404 {
		t.Fatalf("denied %d, missing %d", denied.StatusCode, missing.StatusCode)
	}
	d, m := errorOf(t, denied), errorOf(t, missing)
	if d.Error.Code != "model_not_found" || strings.ReplaceAll(d.Error.Message, "smart", "X") != strings.ReplaceAll(m.Error.Message, "ghost", "X") {
		t.Fatalf("a forbidden model must look like a missing one:\n%+v\n%+v", d, m)
	}
	if resp := h.chat(keyA, ask); resp.StatusCode != 200 {
		t.Fatalf("a team with no list may use every model: %d", resp.StatusCode)
	}
}

func TestListModelsIsPerTeamAndSorted(t *testing.T) {
	h := newHarness(t, options{})
	ids := func(key string) []string {
		resp := h.do(http.MethodGet, "/v1/models", key, "")
		var v struct {
			Object string `json:"object"`
			Data   []struct {
				ID      string `json:"id"`
				OwnedBy string `json:"owned_by"`
			} `json:"data"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&v); err != nil || v.Object != "list" {
			t.Fatalf("%+v %v", v, err)
		}
		var out []string
		for _, d := range v.Data {
			out = append(out, d.ID)
		}
		return out
	}
	if got := strings.Join(ids(keyA), ","); got != "cheap,smart" {
		t.Fatalf("team a sees %q", got)
	}
	if got := strings.Join(ids(keyB), ","); got != "cheap" {
		t.Fatalf("team b sees %q", got)
	}
}

func TestBadRequests(t *testing.T) {
	h := newHarness(t, options{})
	for name, body := range map[string]string{
		"not json":    `hello`,
		"no model":    `{"messages":[{"role":"user","content":"x"}]}`,
		"no messages": `{"model":"smart"}`,
	} {
		t.Run(name, func(t *testing.T) {
			resp := h.chat(keyA, body)
			if resp.StatusCode != 400 || errorOf(t, resp).Error.Code != "invalid_request_error" {
				t.Fatalf("status %d", resp.StatusCode)
			}
		})
	}
	if n := h.mock.Stats().Requests; n != 0 {
		t.Fatalf("a malformed request reached the provider %d times", n)
	}
}

func TestBodyLimit(t *testing.T) {
	h := newHarness(t, options{maxBodyBytes: 1024})
	big := `{"model":"smart","messages":[{"role":"user","content":"` + strings.Repeat("a", 2000) + `"}]}`
	resp := h.chat(keyA, big)
	if resp.StatusCode != 413 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if e := errorOf(t, resp); e.Error.Code != "request_too_large" || !strings.Contains(e.Error.Message, "1024") {
		t.Fatalf("%+v", e)
	}
	if h.mock.Stats().Requests != 0 {
		t.Fatal("an oversized request reached the provider")
	}
}

func TestWrongMethodAndPath(t *testing.T) {
	h := newHarness(t, options{})
	if resp := h.do(http.MethodGet, "/v1/chat/completions", keyA, ""); resp.StatusCode != 405 {
		t.Fatalf("GET on chat completions: %d", resp.StatusCode)
	}
	if resp := h.do(http.MethodGet, "/nowhere", keyA, ""); resp.StatusCode != 404 {
		t.Fatalf("unknown path: %d", resp.StatusCode)
	}
	if resp := h.do(http.MethodGet, "/healthz", "", ""); resp.StatusCode != 200 {
		t.Fatalf("healthz: %d", resp.StatusCode)
	}
}

func TestUpstreamFailuresAreTranslated(t *testing.T) {
	cases := map[string]struct {
		o          options
		status     int
		code       string
		retryAfter string
	}{
		"rate limited": {options{faults: mock.Faults{ErrorRate: 1, ErrorStatus: 429, RetryAfterSeconds: 7}}, 429, "upstream_rate_limited", "7"},
		"server error": {options{faults: mock.Faults{ErrorRate: 1, ErrorStatus: 500}}, 502, "upstream_error", ""},
		"unavailable":  {options{faults: mock.Faults{ErrorRate: 1, ErrorStatus: 503}}, 502, "upstream_error", ""},
		"bad request":  {options{faults: mock.Faults{ErrorRate: 1, ErrorStatus: 400}}, 400, "upstream_rejected_request", ""},
		"gateway key":  {options{providerKey: "right", gatewayKey: "wrong"}, 502, "upstream_auth_failed", ""},
		"forbidden":    {options{faults: mock.Faults{ErrorRate: 1, ErrorStatus: 403}}, 502, "upstream_auth_failed", ""},
		"timeout":      {options{faults: mock.Faults{Hang: true}, requestTO: 150 * time.Millisecond}, 504, "upstream_timeout", ""},
	}
	for name, tc := range cases {
		for _, body := range []string{ask, askStream} {
			t.Run(name+" stream="+body[len(body)-3:len(body)-2], func(t *testing.T) {
				h := newHarness(t, tc.o)
				resp := h.chat(keyA, body)
				if resp.StatusCode != tc.status {
					t.Fatalf("status %d, want %d", resp.StatusCode, tc.status)
				}
				if e := errorOf(t, resp); e.Error.Code != tc.code {
					t.Fatalf("code %q, want %q", e.Error.Code, tc.code)
				}
				if got := resp.Header.Get("Retry-After"); got != tc.retryAfter {
					t.Fatalf("Retry-After %q, want %q", got, tc.retryAfter)
				}
			})
		}
	}
}

func TestUpstreamCredentialsNeverReachTheClient(t *testing.T) {
	h := newHarness(t, options{providerKey: "provider-secret-123", gatewayKey: "wrong-guess"})
	resp := h.chat(keyA, ask)
	body := readAll(t, resp.Body)
	for _, secret := range []string{"provider-secret-123", "wrong-guess"} {
		if strings.Contains(body, secret) || strings.Contains(h.logs.String(), secret) {
			t.Fatalf("%q leaked", secret)
		}
	}
}

func TestUnreachableUpstream(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	url := dead.URL
	dead.Close()
	p := provider.NewOpenAI(provider.OpenAIOptions{Name: "mock1", BaseURL: url + "/v1", RequestTimeout: time.Second, StreamIdleTimeout: time.Second})
	h := fromProviders(t, 1<<20, map[string]chat.Provider{"mock1": p}, nil)
	resp := h.chat(keyA, ask)
	if resp.StatusCode != 502 || errorOf(t, resp).Error.Code != "upstream_unreachable" {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestStreaming(t *testing.T) {
	h := newHarness(t, options{})
	resp := h.chat(keyA, askStream)
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" || resp.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("status %d, headers %v", resp.StatusCode, resp.Header)
	}
	ev := events(t, resp.Body)
	if len(ev) < 4 || ev[len(ev)-1] != "[DONE]" {
		t.Fatalf("events: %v", ev)
	}
	var text strings.Builder
	for _, e := range ev[:len(ev)-1] {
		if strings.Contains(e, `"usage"`) {
			t.Fatalf("the client did not ask for usage, but got: %s", e)
		}
		var c struct {
			Model   string `json:"model"`
			Choices []struct {
				Delta struct{ Content string } `json:"delta"`
			} `json:"choices"`
		}
		if err := json.Unmarshal([]byte(e), &c); err != nil || len(c.Choices) != 1 {
			t.Fatalf("%s: %v", e, err)
		}
		if c.Model != "upstream-large" {
			t.Fatalf("model %q", c.Model)
		}
		text.WriteString(c.Choices[0].Delta.Content)
	}
	if !strings.Contains(text.String(), "what is a gateway") {
		t.Fatalf("text = %q", text.String())
	}
}

func TestStreamingUsageChunkOnlyWhenAsked(t *testing.T) {
	h := newHarness(t, options{})
	body := `{"model":"smart","stream":true,"stream_options":{"include_usage":true},"messages":[{"role":"user","content":"hi there"}]}`
	ev := events(t, h.chat(keyA, body).Body)
	var usageChunks int
	for _, e := range ev {
		if strings.Contains(e, `"usage"`) {
			usageChunks++
			if !strings.Contains(e, `"choices":[]`) {
				t.Fatalf("unexpected usage chunk shape: %s", e)
			}
		}
	}
	if usageChunks != 1 {
		t.Fatalf("%d usage chunks", usageChunks)
	}
}

func events(t *testing.T, r io.Reader) []string {
	t.Helper()
	var out []string
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
			out = append(out, v)
		}
	}
	return out
}

func TestStreamArrivesIncrementally(t *testing.T) {
	h := newHarness(t, options{faults: mock.Faults{ChunkDelayMs: 100}})
	start := time.Now()
	resp := h.chat(keyA, strings.Replace(askStream, `"stream":true`, `"stream":true,"max_tokens":6`, 1))
	sc := bufio.NewScanner(resp.Body)
	var first time.Duration
	n := 0
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "data: ") {
			n++
			if n == 2 { // the first content chunk, after the role chunk
				first = time.Since(start)
			}
		}
	}
	total := time.Since(start)
	if first == 0 || first > total/2 {
		t.Fatalf("the first content arrived after %s of %s: the gateway is buffering", first, total)
	}
}

func TestStreamCutMidwayEndsWithAnErrorEventAndNoDone(t *testing.T) {
	h := newHarness(t, options{faults: mock.Faults{CutStreamAfter: 3}})
	resp := h.chat(keyA, askStream)
	if resp.StatusCode != 200 {
		t.Fatalf("the status is already sent, got %d", resp.StatusCode)
	}
	ev := events(t, resp.Body)
	last := ev[len(ev)-1]
	if last == "[DONE]" {
		t.Fatal("an incomplete answer must not end with [DONE]")
	}
	var e apiError
	if err := json.Unmarshal([]byte(last), &e); err != nil || e.Error.Code != "upstream_unreachable" {
		t.Fatalf("the last event should be an error: %q (%v)", last, err)
	}
	if !strings.Contains(h.logs.String(), `"outcome":"stream_error"`) {
		t.Fatalf("not logged as a stream error:\n%s", h.logs.String())
	}
}

func TestStreamIdleUpstreamEndsWithATimeoutEvent(t *testing.T) {
	h := newHarness(t, options{faults: mock.Faults{ChunkDelayMs: 600}, idleTO: 100 * time.Millisecond})
	ev := events(t, h.chat(keyA, askStream).Body)
	var e apiError
	if len(ev) == 0 || json.Unmarshal([]byte(ev[len(ev)-1]), &e) != nil || e.Error.Code != "upstream_timeout" {
		t.Fatalf("events: %v", ev)
	}
}

// fakeProvider is a provider whose behaviour a test writes out.
type fakeProvider struct {
	chat   func(ctx context.Context, req *chat.Request, model string) (*chat.Response, error)
	stream func(ctx context.Context, req *chat.Request, model string) (chat.Stream, error)
}

func (fakeProvider) Name() string { return "mock1" }
func (f fakeProvider) Chat(ctx context.Context, r *chat.Request, m string) (*chat.Response, error) {
	return f.chat(ctx, r, m)
}
func (f fakeProvider) Stream(ctx context.Context, r *chat.Request, m string) (chat.Stream, error) {
	return f.stream(ctx, r, m)
}

type fakeStream struct {
	recv   func() (chat.Chunk, error)
	closed chan struct{}
}

func (s *fakeStream) Recv() (chat.Chunk, error) { return s.recv() }
func (s *fakeStream) Close() error {
	select {
	case <-s.closed:
	default:
		close(s.closed)
	}
	return nil
}

func TestClientDisconnectCancelsTheUpstream(t *testing.T) {
	upstreamCtx := make(chan context.Context, 1)
	st := &fakeStream{closed: make(chan struct{})}
	first := true
	fp := fakeProvider{stream: func(ctx context.Context, _ *chat.Request, _ string) (chat.Stream, error) {
		upstreamCtx <- ctx
		st.recv = func() (chat.Chunk, error) {
			if first {
				first = false
				return chat.Chunk{Data: []byte(`{"choices":[{"delta":{"content":"hi"}}]}`)}, nil
			}
			<-ctx.Done() // a provider that goes quiet until it is cancelled
			return chat.Chunk{}, ctx.Err()
		}
		return st, nil
	}}
	h := fromProviders(t, 1<<20, map[string]chat.Provider{"mock1": fp}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.gw.URL+"/v1/chat/completions", strings.NewReader(askStream))
	req.Header.Set("Authorization", "Bearer "+keyA)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(resp.Body).ReadString('\n')
	if !strings.HasPrefix(line, "data: ") {
		t.Fatalf("first line %q", line)
	}
	cancel()
	resp.Body.Close()

	uctx := <-upstreamCtx
	select {
	case <-uctx.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("the upstream call kept running after the client left")
	}
	select {
	case <-st.closed:
	case <-time.After(2 * time.Second):
		t.Fatal("the upstream stream was never closed")
	}
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(h.logs.String(), `"outcome":"client_gone"`) {
		if time.Now().After(deadline) {
			t.Fatalf("not logged as client_gone:\n%s", h.logs.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestEmptyUpstreamStreamIsAnError(t *testing.T) {
	fp := fakeProvider{stream: func(context.Context, *chat.Request, string) (chat.Stream, error) {
		return &fakeStream{closed: make(chan struct{}), recv: func() (chat.Chunk, error) { return chat.Chunk{}, io.EOF }}, nil
	}}
	h := fromProviders(t, 1<<20, map[string]chat.Provider{"mock1": fp}, nil)
	resp := h.chat(keyA, askStream)
	if resp.StatusCode != 502 {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestUnknownFieldsReachTheUpstream(t *testing.T) {
	var got map[string]json.RawMessage
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		io.WriteString(w, `{"choices":[]}`)
	}))
	defer up.Close()
	p := provider.NewOpenAI(provider.OpenAIOptions{Name: "mock1", BaseURL: up.URL, RequestTimeout: time.Second, StreamIdleTimeout: time.Second})
	h := fromProviders(t, 1<<20, map[string]chat.Provider{"mock1": p}, nil)
	body := `{"model":"smart","messages":[{"role":"user","content":"x"}],"temperature":0.1,"tools":[{"type":"function"}],"vendor_flag":true}`
	if resp := h.chat(keyA, body); resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if string(got["model"]) != `"upstream-large"` || string(got["temperature"]) != `0.1` || string(got["vendor_flag"]) != `true` || string(got["tools"]) != `[{"type":"function"}]` {
		t.Fatalf("the upstream received %v", got)
	}
}

func TestRequestID(t *testing.T) {
	h := newHarness(t, options{})
	if got := h.chat(keyA, ask).Header.Get("X-Request-Id"); !strings.HasPrefix(got, "req_") || len(got) != 20 {
		t.Fatalf("generated id %q", got)
	}
	resp := h.do(http.MethodPost, "/v1/chat/completions", keyA, ask, "X-Request-Id", "trace-42.a")
	if got := resp.Header.Get("X-Request-Id"); got != "trace-42.a" {
		t.Fatalf("a plain caller id should be kept, got %q", got)
	}
	for _, bad := range []string{"has space", strings.Repeat("a", 65), "new\tline", "semi;colon"} {
		resp := h.do(http.MethodPost, "/v1/chat/completions", keyA, ask, "X-Request-Id", bad)
		if got := resp.Header.Get("X-Request-Id"); got == bad || !strings.HasPrefix(got, "req_") {
			t.Fatalf("an unsafe id %q was kept as %q", bad, got)
		}
	}
}

func TestAccessLog(t *testing.T) {
	h := newHarness(t, options{})
	// The log line is written when the handler returns, which is after the client has the whole answer. Reading each
	// body to its end, and then waiting for the line, keeps the order of the lines the order of the requests.
	for i, send := range []func() *http.Response{
		func() *http.Response { return h.chat(keyA, ask) },
		func() *http.Response { return h.chat(keyA, askStream) },
		func() *http.Response { return h.chat("wrong", ask) },
	} {
		readAll(t, send().Body)
		waitForLogLines(t, h, i+1)
	}

	var lines []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(h.logs.String()), "\n") {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("a log line is not JSON: %q", l)
		}
		lines = append(lines, m)
	}
	if len(lines) != 3 {
		t.Fatalf("%d log lines", len(lines))
	}
	plain := lines[0]
	if plain["team"] != "team-a" || plain["key"] != "a1" || plain["model"] != "smart" || plain["provider"] != "mock1" || plain["outcome"] != "ok" {
		t.Fatalf("%v", plain)
	}
	if plain["prompt_tokens"] != float64(4) || plain["completion_tokens"].(float64) == 0 {
		t.Fatalf("token counts missing: %v", plain)
	}
	if lines[1]["stream"] != true || lines[1]["ttft_ms"] == nil || lines[1]["prompt_tokens"] != float64(4) {
		t.Fatalf("a streamed request should log time to first token and usage: %v", lines[1])
	}
	if lines[2]["outcome"] != "unauthorized" || lines[2]["status"] != float64(401) || lines[2]["team"] != nil {
		t.Fatalf("%v", lines[2])
	}
	all := h.logs.String()
	for _, secret := range []string{keyA, "what is a gateway", "Bearer"} {
		if strings.Contains(all, secret) {
			t.Fatalf("the log contains %q", secret)
		}
	}
}

func waitForLogLines(t *testing.T, h *harness, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for strings.Count(h.logs.String(), "\n") < n {
		if time.Now().After(deadline) {
			t.Fatalf("waited for %d log lines, have:\n%s", n, h.logs.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestNewRefusesBrokenWiring(t *testing.T) {
	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	if _, err := New(testConfig(1<<20), map[string]chat.Provider{}, log); err == nil || !strings.Contains(err.Error(), "was not built") {
		t.Fatalf("missing provider: %v", err)
	}
	cfg := testConfig(1 << 20)
	cfg.Teams[0].Keys[0].SHA256 = "xyz"
	fp := fakeProvider{}
	if _, err := New(cfg, map[string]chat.Provider{"mock1": fp}, log); err == nil || !strings.Contains(err.Error(), "bad sha256") {
		t.Fatalf("bad hash: %v", err)
	}
}

func TestPlainUpstreamErrorOnNonStreamIsLogged(t *testing.T) {
	fp := fakeProvider{chat: func(context.Context, *chat.Request, string) (*chat.Response, error) {
		return nil, &chat.UpstreamError{Provider: "mock1", Status: 500, Body: []byte(`{"error":{"message":"kaboom"}}`)}
	}}
	h := fromProviders(t, 1<<20, map[string]chat.Provider{"mock1": fp}, nil)
	h.chat(keyA, ask)
	logs := h.logs.String()
	if !strings.Contains(logs, "kaboom") || !strings.Contains(logs, `"level":"WARN"`) {
		t.Fatalf("the failure should be logged as a warning with its cause:\n%s", logs)
	}
}

func TestClassify(t *testing.T) {
	status, code, _ := classify(errors.New("plain"))
	if status != 502 || code != "upstream_unreachable" {
		t.Fatalf("%d %s", status, code)
	}
	status, code, _ = classify(context.DeadlineExceeded)
	if status != 504 || code != "upstream_timeout" {
		t.Fatalf("%d %s", status, code)
	}
	status, code, msg := classify(&chat.UpstreamError{Status: 422, Body: []byte(`{"error":{"message":"bad field"}}`)})
	if status != 422 || code != "upstream_rejected_request" || !strings.Contains(msg, "bad field") {
		t.Fatalf("%d %s %s", status, code, msg)
	}
}

func TestClientDisconnectOnAPlainRequestIsNotAnUpstreamFailure(t *testing.T) {
	entered := make(chan struct{})
	fp := fakeProvider{chat: func(ctx context.Context, _ *chat.Request, _ string) (*chat.Response, error) {
		close(entered)
		<-ctx.Done()
		return nil, &chat.UpstreamError{Provider: "mock1", Err: ctx.Err()}
	}}
	h := fromProviders(t, 1<<20, map[string]chat.Provider{"mock1": fp}, nil)

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, h.gw.URL+"/v1/chat/completions", strings.NewReader(ask))
	req.Header.Set("Authorization", "Bearer "+keyA)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			resp.Body.Close()
		}
	}()
	<-entered
	cancel()
	<-done
	waitForLogLines(t, h, 1)
	logs := h.logs.String()
	if !strings.Contains(logs, `"outcome":"client_gone"`) || strings.Contains(logs, "upstream_error") || strings.Contains(logs, `"level":"WARN"`) {
		t.Fatalf("a client that left is not an upstream failure:\n%s", logs)
	}
}
