package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/gateway"
	"github.com/sungwoonpk/llm-gateway/internal/mock"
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
	cfg := map[string]any{
		"listen":    "127.0.0.1:0",
		"providers": []any{map[string]any{"name": "up", "base_url": upstream + "/v1", "api_key_env": "UP_KEY", "request_timeout": "5s", "stream_idle_timeout": "5s"}},
		"models":    []any{map[string]any{"alias": "smart", "targets": []any{map[string]any{"provider": "up", "model": "real"}}}},
		"teams":     []any{map[string]any{"name": "t", "keys": []any{map[string]any{"id": "k", "sha256": gateway.HashKey("lgw-test")}}}},
	}
	b, _ := json.Marshal(cfg)
	path := filepath.Join(t.TempDir(), "gateway.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

var listening = regexp.MustCompile(`"addr":"([^"]+)"`)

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
