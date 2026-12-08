package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"

	"github.com/sungwoonpk/llm-gateway/internal/config"
	"github.com/sungwoonpk/llm-gateway/internal/gateway"
	"github.com/sungwoonpk/llm-gateway/internal/mock"
	"github.com/sungwoonpk/llm-gateway/internal/usage"
)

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

func noEnv(string) string { return "" }

func TestUsage(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(context.Background(), nil, noEnv, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "Usage:") {
		t.Fatalf("no arguments: %d %q", code, errOut.String())
	}
	out.Reset()
	if code := run(context.Background(), []string{"help"}, noEnv, &out, &errOut); code != 0 || !strings.Contains(out.String(), "serve") {
		t.Fatalf("help: %d", code)
	}
	errOut.Reset()
	if code := run(context.Background(), []string{"launch"}, noEnv, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), `unknown command "launch"`) {
		t.Fatalf("unknown command: %d %q", code, errOut.String())
	}
}

func TestKeygen(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"keygen", "-id", "search-prod"}, noEnv, &out, &errOut); code != 0 {
		t.Fatalf("%d %s", code, errOut.String())
	}
	key := regexp.MustCompile(`lgw-[0-9a-f]{48}`).FindString(out.String())
	if key == "" {
		t.Fatalf("no key in %q", out.String())
	}
	if !strings.Contains(out.String(), `"id": "search-prod"`) || !strings.Contains(out.String(), gateway.HashKey(key)) {
		t.Fatalf("the hash does not belong to the key:\n%s", out.String())
	}
	// The hash goes in a file, the key goes to a person: the file must not hold the key.
	snippet := out.String()[strings.Index(out.String(), "{\"id\""):]
	if strings.Contains(snippet, key) {
		t.Fatal("the configuration snippet contains the key")
	}
	var again bytes.Buffer
	run(context.Background(), []string{"keygen"}, noEnv, &again, &errOut)
	if regexp.MustCompile(`lgw-[0-9a-f]{48}`).FindString(again.String()) == key {
		t.Fatal("two runs made the same key")
	}
}

func writeConfig(t *testing.T, upstream string) string {
	t.Helper()
	return writeConfigWith(t, upstream, nil)
}

// writeConfigWith lets a test add to the configuration before it is written.
func writeConfigWith(t *testing.T, upstream string, edit func(cfg map[string]any)) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gateway.json")
	rewriteConfig(t, path, upstream, edit)
	return path
}

// rewriteConfig writes the configuration of writeConfigWith to a file that may already exist, as an operator edits one.
func rewriteConfig(t *testing.T, path, upstream string, edit func(cfg map[string]any)) {
	t.Helper()
	cfg := map[string]any{
		"listen":    "127.0.0.1:0",
		"providers": []any{map[string]any{"name": "up", "base_url": upstream + "/v1", "api_key_env": "UP_KEY", "request_timeout": "5s", "stream_idle_timeout": "5s"}},
		"models":    []any{map[string]any{"alias": "smart", "targets": []any{map[string]any{"provider": "up", "model": "real"}}}},
		"teams":     []any{map[string]any{"name": "t", "keys": []any{map[string]any{"id": "k", "sha256": gateway.HashKey("lgw-test")}}}},
	}
	if edit != nil {
		edit(cfg)
	}
	b, _ := json.Marshal(cfg)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

var listening = regexp.MustCompile(`"msg":"listening","addr":"([^"]+)"`)

func waitFor(t *testing.T, buf *syncBuffer, re *regexp.Regexp) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if m := re.FindStringSubmatch(buf.String()); m != nil {
			return m[1]
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("never saw %v in:\n%s", re, buf.String())
	return ""
}

func TestServeEndToEnd(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{Name: "up", APIKey: "provider-key"}))
	defer up.Close()
	path := writeConfig(t, up.URL)

	ctx, cancel := context.WithCancel(context.Background())
	stderr := &syncBuffer{}
	code := make(chan int, 1)
	env := func(k string) string {
		if k == "UP_KEY" {
			return "provider-key"
		}
		return ""
	}
	go func() { code <- run(ctx, []string{"serve", "-config", path}, env, io.Discard, stderr) }()
	addr := waitFor(t, stderr, listening)

	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/v1/chat/completions", strings.NewReader(`{"model":"smart","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Authorization", "Bearer lgw-test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), "hello") {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}

	cancel()
	select {
	case c := <-code:
		if c != 0 {
			t.Fatalf("exit code %d:\n%s", c, stderr.String())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not stop")
	}
	if !strings.Contains(stderr.String(), `"msg":"stopped"`) {
		t.Fatalf("no clean stop in the log:\n%s", stderr.String())
	}
	if strings.Contains(stderr.String(), "provider-key") || strings.Contains(stderr.String(), "lgw-test") {
		t.Fatal("a secret reached the log")
	}
}

func TestServeRefusesToStart(t *testing.T) {
	good := writeConfig(t, "http://127.0.0.1:1")
	empty := filepath.Join(t.TempDir(), "empty.json")
	os.WriteFile(empty, []byte(`{}`), 0o600)
	cases := map[string]struct {
		args []string
		env  func(string) string
		code int
		want string
	}{
		"no config flag":     {[]string{"serve"}, noEnv, 2, "-config is required"},
		"missing file":       {[]string{"serve", "-config", "/nope/x.json"}, noEnv, 1, "no such file"},
		"invalid config":     {[]string{"serve", "-config", empty}, noEnv, 1, "at least one provider"},
		"missing key in env": {[]string{"serve", "-config", good}, noEnv, 1, "UP_KEY is not set"},
		"bad log level":      {[]string{"serve", "-config", good, "-log-level", "loud"}, noEnv, 2, "-log-level"},
		"unknown flag":       {[]string{"serve", "-bogus"}, noEnv, 2, "flag provided but not defined"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var errOut bytes.Buffer
			if code := run(context.Background(), tc.args, tc.env, io.Discard, &errOut); code != tc.code || !strings.Contains(errOut.String(), tc.want) {
				t.Fatalf("code %d, stderr %q; want %d containing %q", code, errOut.String(), tc.code, tc.want)
			}
		})
	}
}

func TestServeFailsWhenThePortIsTaken(t *testing.T) {
	up := httptest.NewServer(http.NotFoundHandler())
	defer up.Close()
	taken := httptest.NewServer(http.NotFoundHandler())
	defer taken.Close()
	path := writeConfig(t, up.URL)
	b, _ := os.ReadFile(path)
	b = bytes.Replace(b, []byte("127.0.0.1:0"), []byte(strings.TrimPrefix(taken.URL, "http://")), 1)
	os.WriteFile(path, b, 0o600)
	var errOut bytes.Buffer
	env := func(string) string { return "k" }
	if code := run(context.Background(), []string{"serve", "-config", path}, env, io.Discard, &errOut); code != 1 || !strings.Contains(errOut.String(), "address already in use") {
		t.Fatalf("%d %q", code, errOut.String())
	}
}

func TestMockCommand(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	stderr := &syncBuffer{}
	code := make(chan int, 1)
	go func() {
		code <- run(ctx, []string{"mock", "-addr", "127.0.0.1:0", "-name", "bravo", "-faults", `{"error_rate":1,"error_status":418}`}, noEnv, io.Discard, stderr)
	}()
	addr := waitFor(t, stderr, regexp.MustCompile(`listening on http://([^/]+)/v1`))
	resp, err := http.Post("http://"+addr+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"x"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 418 {
		t.Fatalf("the -faults flag was not applied: %d", resp.StatusCode)
	}
	cancel()
	if c := <-code; c != 0 {
		t.Fatalf("exit %d", c)
	}

	var errOut bytes.Buffer
	if c := run(context.Background(), []string{"mock", "-faults", `{"bogus":1}`}, noEnv, io.Discard, &errOut); c != 2 || !strings.Contains(errOut.String(), "-faults") {
		t.Fatalf("%d %q", c, errOut.String())
	}
}

func TestDemoTellsTheTruth(t *testing.T) {
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"demo"}, noEnv, &out, &errOut); code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out.String(), errOut.String())
	}
	text := out.String()
	for _, want := range []string{
		"1. models the team \"search\" may use: cheap, smart",
		"2. plain request: 200 from mock-openai via mock-openai:ok",
		"3. streamed request: 200,",
		"ends with [DONE]: true",
		"4. requests the gateway refuses:",
		"wrong key: 401 invalid_api_key",
		"model the team may not use: 404 model_not_found",
		"malformed request: 400 invalid_request_error",
		"the providers saw 2 chat requests between them, and none of the 3 refused ones",
		// The outage: two tries on the first provider, then the second answers; the breaker opens and the dead provider
		// is skipped.
		"request 1: 200 from mock-anthropic via mock-openai:http_503 > mock-openai:http_503 > mock-anthropic:ok",
		"request 2: 200 from mock-anthropic via mock-openai:http_503 > mock-openai:circuit_open > mock-anthropic:ok",
		"request 4: 200 from mock-anthropic via mock-openai:circuit_open > mock-anthropic:ok",
		"circuit breaker of mock-openai: open",
		"mock-openai was asked 3 times in all, and the last 2 requests never reached it",
		"6. streamed request during the outage: 200 from mock-anthropic, ends with [DONE]: true",
		// Recovery: the breaker lets a test through, and it closes.
		"request: 200 from mock-openai via mock-openai:ok",
		"circuit breaker of mock-openai: closed",
		"request 1: 502 upstream_error",
		"request 3: 503 all_providers_unavailable, retry after 1 s (mock-openai:circuit_open > mock-anthropic:circuit_open)",
		// Limits: three requests fit in the minute, the fourth and fifth are refused before they reach a provider, and
		// a budget refuses a request once the worst case of one more no longer fits.
		"request 3: 200, 0 left this minute",
		"request 4: 429 rate_limit_exceeded, retry after 20 s",
		"the provider saw 3 of them: a refused request never reaches it",
		"429 budget_exceeded (X-Should-Retry: false, the budget starts again tomorrow)",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("the demo output lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, `"msg":"request"`) {
		t.Error("the access log should only appear with -logs")
	}
	var withLogs bytes.Buffer
	run(context.Background(), []string{"demo", "-logs"}, noEnv, &withLogs, &errOut)
	if !strings.Contains(withLogs.String(), `"msg":"request"`) || !strings.Contains(withLogs.String(), `"msg":"circuit breaker changed"`) {
		t.Error("-logs did not print the access log and the breaker changes")
	}
}

// startServe runs `serve` in this process and returns its address and a function that stops it.
func startServe(t *testing.T, path string, env func(string) string) (addr string, stderr *syncBuffer, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stderr = &syncBuffer{}
	done := make(chan int, 1)
	go func() { done <- run(ctx, []string{"serve", "-config", path}, env, io.Discard, stderr) }()
	addr = waitFor(t, stderr, listening)
	return addr, stderr, func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("serve did not stop")
		}
	}
}

func chatOnce(t *testing.T, addr string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/v1/chat/completions", strings.NewReader(`{"model":"smart","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Authorization", "Bearer lgw-test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func withRedis(addr string, rpm int, policy string) func(map[string]any) {
	return func(cfg map[string]any) {
		cfg["limiter"] = map[string]any{
			"redis": map[string]any{"addr": addr, "timeout": "200ms"}, "on_redis_error": policy, "retry_redis_after": "100ms",
		}
		cfg["teams"].([]any)[0].(map[string]any)["limits"] = map[string]any{"requests_per_minute": rpm}
	}
}

func upKey(k string) string {
	if k == "UP_KEY" {
		return "provider-key"
	}
	return ""
}

func TestTwoInstancesShareOneLimit(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{Name: "up", APIKey: "provider-key"}))
	defer up.Close()
	mr := miniredis.RunT(t)
	path := writeConfigWith(t, up.URL, withRedis(mr.Addr(), 10, "local"))
	a, logsA, stopA := startServe(t, path, upKey)
	defer stopA()
	b, _, stopB := startServe(t, path, upKey)
	defer stopB()
	if !strings.Contains(logsA.String(), `"limiter":"redis"`) {
		t.Fatalf("the start-up log should say where the counters are:\n%s", logsA.String())
	}

	ok, refused := 0, 0
	for i := range 30 {
		addr := a
		if i%2 == 1 {
			addr = b
		}
		switch code := chatOnce(t, addr); code {
		case 200:
			ok++
		case 429:
			refused++
		default:
			t.Fatalf("status %d", code)
		}
	}
	if ok != 10 || refused != 20 {
		t.Fatalf("%d served and %d refused by two instances at 10 a minute, want 10 and 20", ok, refused)
	}
}

func TestTheGatewayStartsAndKeepsServingWithoutRedis(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{Name: "up", APIKey: "provider-key"}))
	defer up.Close()
	mr := miniredis.RunT(t)
	addr := mr.Addr()
	mr.Close() // nothing listens there any more
	path := writeConfigWith(t, up.URL, withRedis(addr, 3, "local"))
	g, logs, stop := startServe(t, path, upKey)
	defer stop()
	var got []int
	for range 5 {
		got = append(got, chatOnce(t, g))
	}
	// Each instance falls back to its own counter: 3 a minute here.
	if want := []int{200, 200, 200, 429, 429}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("statuses %v, want %v\n%s", got, want, logs.String())
	}
	if !strings.Contains(logs.String(), "rate limit store unavailable") {
		t.Fatalf("the outage should be in the log:\n%s", logs.String())
	}
}

func TestTheGatewayRecoversWhenRedisComesBack(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{Name: "up", APIKey: "provider-key"}))
	defer up.Close()
	mr := miniredis.RunT(t)
	path := writeConfigWith(t, up.URL, withRedis(mr.Addr(), 3, "local"))
	g, logs, stop := startServe(t, path, upKey)
	defer stop()

	mr.Close()
	chatOnce(t, g) // notices the outage
	if err := mr.Restart(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(logs.String(), "rate limit store is back") && time.Now().Before(deadline) {
		chatOnce(t, g)
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(logs.String(), "rate limit store is back") {
		t.Fatalf("the recovery was never noticed:\n%s", logs.String())
	}
}

func TestRedisPasswordComesFromTheEnvironment(t *testing.T) {
	up := httptest.NewServer(http.NotFoundHandler())
	defer up.Close()
	path := writeConfigWith(t, up.URL, func(cfg map[string]any) {
		cfg["limiter"] = map[string]any{"redis": map[string]any{"addr": "127.0.0.1:6379", "password_env": "REDIS_PASSWORD"}}
	})
	var errOut bytes.Buffer
	if code := run(context.Background(), []string{"serve", "-config", path}, upKey, io.Discard, &errOut); code != 1 || !strings.Contains(errOut.String(), "REDIS_PASSWORD is not set") {
		t.Fatalf("%d %q", code, errOut.String())
	}
}

func withRedisBudget(addr string) func(map[string]any) {
	return func(cfg map[string]any) {
		cfg["limiter"] = map[string]any{"redis": map[string]any{"addr": addr, "timeout": "200ms"}}
		target := cfg["models"].([]any)[0].(map[string]any)["targets"].([]any)[0].(map[string]any)
		target["price"] = map[string]any{"input_per_million_usd": 100, "output_per_million_usd": 200}
		cfg["teams"].([]any)[0].(map[string]any)["limits"] = map[string]any{"budget_usd": 0.02}
	}
}

func chatWithMaxTokens(t *testing.T, addr string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/v1/chat/completions", strings.NewReader(`{"model":"smart","max_tokens":40,"messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Authorization", "Bearer lgw-test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func TestTwoInstancesShareOneBudget(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{Name: "up", APIKey: "provider-key"}))
	defer up.Close()

	// How many requests fit in the budget when one instance serves them all...
	mrOne := miniredis.RunT(t)
	one, _, stopOne := startServe(t, writeConfigWith(t, up.URL, withRedisBudget(mrOne.Addr())), upKey)
	defer stopOne()
	alone := 0
	for range 60 {
		if chatWithMaxTokens(t, one) == 200 {
			alone++
		}
	}
	if alone < 3 || alone > 55 {
		t.Fatalf("the budget should run out part of the way through the test, %d of 60 were served", alone)
	}

	// ...must be how many fit when two instances take turns, because they spend from the same Redis.
	mrTwo := miniredis.RunT(t)
	path := writeConfigWith(t, up.URL, withRedisBudget(mrTwo.Addr()))
	a, _, stopA := startServe(t, path, upKey)
	defer stopA()
	b, _, stopB := startServe(t, path, upKey)
	defer stopB()
	together := 0
	for i := range 60 {
		addr := a
		if i%2 == 1 {
			addr = b
		}
		if chatWithMaxTokens(t, addr) == 200 {
			together++
		}
	}
	if together != alone {
		t.Fatalf("one instance served %d requests and two sharing a Redis served %d, want the same", alone, together)
	}
}

var metricsAddr = regexp.MustCompile(`"msg":"serving metrics","addr":"([^"]+)"`)

func withObservability(metricsListen, otlp string) func(map[string]any) {
	return func(cfg map[string]any) {
		o := map[string]any{}
		if metricsListen != "" {
			o["metrics_listen"] = metricsListen
		}
		if otlp != "" {
			o["tracing"] = map[string]any{"otlp_endpoint": otlp, "service_name": "gw-e2e"}
		}
		cfg["observability"] = o
	}
}

func get(t *testing.T, url string) (int, string) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestMetricsAreServedOnTheirOwnListener(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{Name: "up", APIKey: "provider-key"}))
	defer up.Close()
	path := writeConfigWith(t, up.URL, withObservability("127.0.0.1:0", ""))
	api, logs, stop := startServe(t, path, upKey)
	defer stop()
	metrics := waitFor(t, logs, metricsAddr)

	if code := chatOnce(t, api); code != 200 {
		t.Fatalf("status %d", code)
	}
	code, page := get(t, "http://"+metrics+"/metrics")
	if code != 200 || !strings.Contains(page, `llm_gateway_requests_total{model="smart",outcome="ok",provider="up",status="200",team="t"} 1`) {
		t.Fatalf("%d\n%s", code, page)
	}
	if !strings.Contains(page, `llm_gateway_circuit_breaker_state{provider="up"} 0`) || !strings.Contains(page, "go_goroutines") {
		t.Fatal("the breaker gauge and the runtime metrics should be there from the start")
	}
	// Clients of the API must not be able to read the page, and the metrics listener serves nothing else.
	if code, _ := get(t, "http://"+api+"/metrics"); code != 404 {
		t.Fatalf("the API listener answered /metrics with %d", code)
	}
	if code, _ := get(t, "http://"+metrics+"/v1/models"); code != 404 {
		t.Fatalf("the metrics listener answered /v1/models with %d", code)
	}
}

func TestTheGatewayWithoutObservabilityServesNoMetrics(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{Name: "up", APIKey: "provider-key"}))
	defer up.Close()
	_, logs, stop := startServe(t, writeConfig(t, up.URL), upKey)
	defer stop()
	if strings.Contains(logs.String(), "serving metrics") || strings.Contains(logs.String(), "exporting traces") {
		t.Fatalf("telemetry should be off by default:\n%s", logs.String())
	}
}

func TestSpansAreSentToTheEndpointAndFlushedOnShutdown(t *testing.T) {
	var mu sync.Mutex
	var names []string
	otlp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var msg collector.ExportTraceServiceRequest
		if r.URL.Path == "/v1/traces" && proto.Unmarshal(b, &msg) == nil {
			mu.Lock()
			for _, rs := range msg.ResourceSpans {
				for _, ss := range rs.ScopeSpans {
					for _, s := range ss.Spans {
						names = append(names, s.Name)
					}
				}
			}
			mu.Unlock()
		}
	}))
	defer otlp.Close()
	up := httptest.NewServer(mock.New(mock.Options{Name: "up", APIKey: "provider-key"}))
	defer up.Close()
	path := writeConfigWith(t, up.URL, withObservability("", otlp.URL))
	api, logs, stop := startServe(t, path, upKey)
	if code := chatOnce(t, api); code != 200 {
		t.Fatalf("status %d", code)
	}
	stop() // the batch has not been sent yet, because the batch timeout is a second: shutdown must send it
	mu.Lock()
	defer mu.Unlock()
	got := strings.Join(names, ", ")
	if !strings.Contains(got, "POST /v1/chat/completions") || !strings.Contains(got, "provider.call up") {
		t.Fatalf("spans received: %q\n%s", got, logs.String())
	}
	if !strings.Contains(logs.String(), `"endpoint":"`+otlp.URL+`"`) {
		t.Fatalf("the endpoint should be in the start-up log:\n%s", logs.String())
	}
}

func TestAMetricsPortThatIsTakenStopsStartUp(t *testing.T) {
	up := httptest.NewServer(http.NotFoundHandler())
	defer up.Close()
	taken := httptest.NewServer(http.NotFoundHandler())
	defer taken.Close()
	path := writeConfigWith(t, up.URL, withObservability(strings.TrimPrefix(taken.URL, "http://"), ""))
	var errOut bytes.Buffer
	if code := run(context.Background(), []string{"serve", "-config", path}, upKey, io.Discard, &errOut); code != 1 || !strings.Contains(errOut.String(), "address already in use") {
		t.Fatalf("%d %q", code, errOut.String())
	}
}

func TestTheComposeExampleHangsTogether(t *testing.T) {
	dir := "../../examples/compose"
	cfg, err := config.Load(dir + "/gateway.json")
	if err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		b, err := os.ReadFile(dir + "/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	// The demo keys are published in the script and the README, so the hashes in the configuration must be theirs.
	traffic, _ := os.ReadFile("../../scripts/send-traffic.sh")
	for _, tc := range []struct{ team, key string }{{"search", "lgw-compose-demo-key"}, {"interns", "lgw-compose-interns-key"}} {
		var found bool
		for _, team := range cfg.Teams {
			if team.Name == tc.team && team.Keys[0].SHA256 == gateway.HashKey(tc.key) {
				found = true
			}
		}
		if !found {
			t.Errorf("team %s does not have the key %s", tc.team, tc.key)
		}
		if !strings.Contains(string(traffic), tc.key) {
			t.Errorf("scripts/send-traffic.sh does not use %s", tc.key)
		}
	}
	// Prometheus must scrape the port the gateway serves metrics on, and the gateway must send spans to the port
	// Tempo receives them on, under the names compose gives the services.
	_, metricsPort, _ := net.SplitHostPort(cfg.Observability.MetricsListen)
	if !strings.Contains(read("prometheus.yml"), "gateway:"+metricsPort) {
		t.Errorf("prometheus.yml does not scrape gateway:%s", metricsPort)
	}
	u, _ := url.Parse(cfg.Observability.Tracing.OTLPEndpoint)
	if u.Hostname() != "tempo" || !strings.Contains(read("tempo.yaml"), "0.0.0.0:"+u.Port()) {
		t.Errorf("the gateway sends spans to %s, which Tempo does not receive on", u.Host)
	}
	compose := read("compose.yaml")
	for _, want := range []string{"redis:", "tempo:", "prometheus:", "grafana:", "mock-openai:", "mock-anthropic:", "gateway:"} {
		if !strings.Contains(compose, "\n  "+want) {
			t.Errorf("compose.yaml has no service %s", want)
		}
	}
	// The gateway and the mocks share one image. If more than one service builds it, Compose builds them in parallel and
	// they race to name it ("image already exists").
	if n := strings.Count(compose, "build:\n"); n != 1 {
		t.Errorf("the shared image must be built by one service, compose.yaml has %d build sections", n)
	}
	if !strings.Contains(compose, "<<: *gateway-image\n    build:") {
		t.Errorf("the build section belongs to a service, not to the settings every service copies")
	}
	if cfg.Limiter.Redis == nil || cfg.Limiter.Redis.Addr != "redis:6379" {
		t.Errorf("the limiter should use the redis service: %+v", cfg.Limiter.Redis)
	}
	for _, p := range cfg.Providers {
		if !strings.Contains(compose, strings.TrimPrefix(strings.SplitN(p.BaseURL, "/v1", 2)[0], "http://")[len(p.Name):]) {
			t.Errorf("provider %s at %s: its port is not in compose.yaml", p.Name, p.BaseURL)
		}
	}
	for _, f := range []string{"grafana/provisioning/datasources/datasources.yml", "grafana/provisioning/dashboards/dashboards.yml"} {
		if !strings.Contains(read(f), "apiVersion: 1") {
			t.Errorf("%s is not a Grafana provisioning file", f)
		}
	}
	if !strings.Contains(read("grafana/provisioning/datasources/datasources.yml"), "uid: prometheus") {
		t.Error("the dashboard refers to a datasource with the uid prometheus")
	}
}

func TestAnUnreachableCollectorIsReportedOnceInTheGatewaysOwnLog(t *testing.T) {
	var out bytes.Buffer
	log, _ := newLogger(&out, "info")
	handle := rateLimitedErrors(log, time.Hour)
	for range 50 {
		handle(io.ErrUnexpectedEOF)
	}
	if n := strings.Count(out.String(), "trace export failed"); n != 1 {
		t.Fatalf("%d lines for 50 errors:\n%s", n, out.String())
	}
	if !strings.HasPrefix(strings.TrimSpace(out.String()), "{") {
		t.Fatalf("not JSON: %s", out.String())
	}
	out.Reset()
	handle = rateLimitedErrors(log, 0)
	handle(io.ErrUnexpectedEOF)
	handle(io.ErrUnexpectedEOF)
	if n := strings.Count(out.String(), "trace export failed"); n != 2 {
		t.Fatalf("with no interval every error should be logged, got %d", n)
	}
}

// usageOf reads GET /v1/usage with the test key and returns the requests the key and its team have made so far.
func usageOf(t *testing.T, addr string) (code int, key, team int64) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/v1/usage", nil)
	req.Header.Set("Authorization", "Bearer lgw-test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var r struct {
		Totals     struct{ Requests int64 } `json:"totals"`
		TeamTotals struct{ Requests int64 } `json:"team_totals"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&r)
	return resp.StatusCode, r.Totals.Requests, r.TeamTotals.Requests
}

// eventually polls until f is true, for up to five seconds.
func eventually(t *testing.T, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("never happened: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestUsageIsReportedToTheKeyAndToTheOperatorOnTheMetricsListener(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{Name: "up", APIKey: "provider-key"}))
	defer up.Close()
	path := writeConfigWith(t, up.URL, withObservability("127.0.0.1:0", ""))
	api, logs, stop := startServe(t, path, upKey)
	defer stop()
	metrics := waitFor(t, logs, metricsAddr)
	for range 3 {
		if code := chatOnce(t, api); code != 200 {
			t.Fatalf("status %d", code)
		}
	}
	if code, key, team := usageOf(t, api); code != 200 || key != 3 || team != 3 {
		t.Fatalf("the key's report: %d, key %d, team %d", code, key, team)
	}
	code, page := get(t, "http://"+metrics+"/usage")
	var r struct {
		Totals struct {
			Requests, OK int64
			CostUSD      float64 `json:"cost_usd"`
		}
		Teams []struct {
			Team string
			Keys []struct {
				Key        string
				Configured bool
			}
		}
	}
	if err := json.Unmarshal([]byte(page), &r); err != nil || code != 200 {
		t.Fatalf("%d %v\n%s", code, err, page)
	}
	if r.Totals.Requests != 3 || r.Totals.OK != 3 || len(r.Teams) != 1 || r.Teams[0].Team != "t" || r.Teams[0].Keys[0].Key != "k" || !r.Teams[0].Keys[0].Configured {
		t.Fatalf("the operator's report: %s", page)
	}
	// The operator's report is on the listener that clients cannot reach, and not on the API.
	if code, _ := get(t, "http://"+api+"/usage"); code != 404 {
		t.Fatalf("the API listener answered /usage with %d", code)
	}
	if !strings.Contains(logs.String(), `"usage_path":"/usage"`) {
		t.Fatalf("the start-up log should say where the report is:\n%s", logs.String())
	}
}

func TestTwoInstancesOnOneRedisReportTheSameUsage(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{Name: "up", APIKey: "provider-key"}))
	defer up.Close()
	mr := miniredis.RunT(t)
	path := writeConfigWith(t, up.URL, withRedis(mr.Addr(), 1000, "local"))
	a, _, stopA := startServe(t, path, upKey)
	defer stopA()
	b, _, stopB := startServe(t, path, upKey)
	defer stopB()
	for i := range 10 {
		addr := a
		if i%2 == 1 {
			addr = b
		}
		if code := chatOnce(t, addr); code != 200 {
			t.Fatalf("status %d", code)
		}
	}
	// Each instance writes its own totals once a second, so ask until both have.
	for _, addr := range []string{a, b} {
		eventually(t, "an instance reporting all ten requests", func() bool {
			code, key, team := usageOf(t, addr)
			return code == 200 && key == 10 && team == 10
		})
	}
}

func TestTheLastTotalsAreWrittenWhenTheGatewayStops(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{Name: "up", APIKey: "provider-key"}))
	defer up.Close()
	mr := miniredis.RunT(t)
	path := writeConfigWith(t, up.URL, withRedis(mr.Addr(), 1000, "local"))
	addr, _, stop := startServe(t, path, upKey)
	for range 4 {
		chatOnce(t, addr)
	}
	stop() // well inside the one-second flush interval, so only the flush on the way out can write them
	var found string
	for _, k := range mr.Keys() {
		if strings.Contains(k, ":usage:") {
			found = k
		}
	}
	if found == "" {
		t.Fatalf("no usage was written before the gateway stopped; keys: %v", mr.Keys())
	}
	// The field is the counter, the length of the model alias, the alias and the key id (see internal/usage/redis.go).
	if got := mr.HGet(found, "requests:5:smart:k"); got != "4" {
		fields, _ := mr.HKeys(found)
		t.Fatalf("%s requests:5:smart:k = %q, want 4; fields: %v", found, got, fields)
	}
}

func TestUsageSurvivesRedisBeingAway(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{Name: "up", APIKey: "provider-key"}))
	defer up.Close()
	mr := miniredis.RunT(t)
	path := writeConfigWith(t, up.URL, withRedis(mr.Addr(), 1000, "allow"))
	g, logs, stop := startServe(t, path, upKey)
	defer stop()
	chatOnce(t, g)
	eventually(t, "the first request in Redis", func() bool { code, key, _ := usageOf(t, g); return code == 200 && key == 1 })

	mr.Close()
	for range 3 {
		if code := chatOnce(t, g); code != 200 {
			t.Fatalf("a request must not depend on the usage store: %d", code)
		}
	}
	if code, _, _ := usageOf(t, g); code != 503 {
		t.Fatalf("while Redis is away the report cannot be read: %d", code)
	}
	eventually(t, "the failure in the log", func() bool { return strings.Contains(logs.String(), "could not write usage totals") })

	if err := mr.Restart(); err != nil {
		t.Fatal(err)
	}
	// The three that were counted while it was away are written when it is back, and the first one is not counted twice.
	eventually(t, "all four requests in Redis", func() bool { code, key, _ := usageOf(t, g); return code == 200 && key == 4 })
	eventually(t, "the recovery in the log", func() bool { return strings.Contains(logs.String(), "usage totals are being written again") })
}

func TestTheUsageLedgerUsesTheRedisPasswordToo(t *testing.T) {
	up := httptest.NewServer(mock.New(mock.Options{Name: "up", APIKey: "provider-key"}))
	defer up.Close()
	mr := miniredis.RunT(t)
	mr.RequireAuth("s3cret")
	path := writeConfigWith(t, up.URL, func(cfg map[string]any) {
		cfg["limiter"] = map[string]any{"redis": map[string]any{"addr": mr.Addr(), "timeout": "200ms", "password_env": "REDIS_PASSWORD"}}
	})
	env := func(k string) string {
		if k == "REDIS_PASSWORD" {
			return "s3cret"
		}
		return upKey(k)
	}
	g, _, stop := startServe(t, path, env)
	defer stop()
	chatOnce(t, g)
	eventually(t, "the request in the usage report, read back through the authenticated Redis", func() bool {
		code, key, _ := usageOf(t, g)
		return code == 200 && key == 1
	})
}

func TestARecordIsNotWrittenToRedisOnTheRequestPath(t *testing.T) {
	// The ledger flushes in the background. Without its loop running, nothing may reach Redis however many requests are
	// recorded: a write on the request path would make every request wait for Redis.
	mr := miniredis.RunT(t)
	cfg, err := config.Parse([]byte(fmt.Sprintf(`{
		"providers": [{"name": "p", "base_url": "http://127.0.0.1:1"}],
		"models": [{"alias": "m", "targets": [{"provider": "p", "model": "x"}]}],
		"limiter": {"redis": {"addr": %q}},
		"teams": [{"name": "t", "keys": [{"id": "k", "sha256": %q}]}]
	}`, mr.Addr(), gateway.HashKey("x"))))
	if err != nil {
		t.Fatal(err)
	}
	ledger, closer, err := buildUsage(cfg, noEnv, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	ledger.Record(usage.Entry{Team: "t", Key: "k", At: time.Now(), Counts: usage.Counts{Requests: 1}})
	if keys := mr.Keys(); len(keys) != 0 {
		t.Fatalf("a record reached Redis at once: %v", keys)
	}
	if err := ledger.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if keys := mr.Keys(); len(keys) != 1 {
		t.Fatalf("a flush should write it: %v", keys)
	}
}

func writeFile(path, content string) error { return os.WriteFile(path, []byte(content), 0o600) }

func chatWithKey(t *testing.T, addr, key string) int {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, "http://"+addr+"/v1/chat/completions", strings.NewReader(`{"model":"smart","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	return resp.StatusCode
}

func (s *syncBuffer) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b.Reset()
}
