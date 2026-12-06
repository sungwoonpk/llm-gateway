package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
	"github.com/sungwoonpk/llm-gateway/internal/config"
	"github.com/sungwoonpk/llm-gateway/internal/gateway"
	"github.com/sungwoonpk/llm-gateway/internal/httpserve"
	"github.com/sungwoonpk/llm-gateway/internal/mock"
	"github.com/sungwoonpk/llm-gateway/internal/provider"
)

const demoKey = "lgw-demo-key-not-a-secret"

// demoCmd starts a mock provider and a gateway inside this process, on free local ports, and walks through what the
// gateway does. It needs no configuration, no key and no network.
func demoCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("demo", flag.ContinueOnError)
	fs.SetOutput(stderr)
	verbose := fs.Bool("logs", false, "also print the gateway's access log")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()

	// A little latency and a pause between words, so that streaming is visible and the timings are not all zero.
	m := mock.New(mock.Options{Name: "mock-openai", Faults: mock.Faults{LatencyMs: 40, ChunkDelayMs: 15}})
	mockLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(stderr, "demo:", err)
		return 1
	}
	mockURL := "http://" + mockLn.Addr().String()

	cfg := &config.Config{
		MaxBodyBytes: 1 << 20,
		Providers: []config.Provider{{
			Name: "mock-openai", Type: config.ProviderTypeOpenAI, BaseURL: mockURL + "/v1",
			RequestTimeout: config.Duration{Duration: 10 * time.Second}, StreamIdleTimeout: config.Duration{Duration: 10 * time.Second},
		}},
		Models: []config.Model{
			{Alias: "smart", Provider: "mock-openai", Model: "mock-large"},
			{Alias: "cheap", Provider: "mock-openai", Model: "mock-small"},
		},
		Teams: []config.Team{
			{Name: "search", Keys: []config.Key{{ID: "demo", SHA256: gateway.HashKey(demoKey)}}},
			{Name: "interns", Models: []string{"cheap"}, Keys: []config.Key{{ID: "demo-intern", SHA256: gateway.HashKey("lgw-demo-intern-key")}}},
		},
	}
	providers, err := provider.Build(cfg.Providers, func(string) string { return "" })
	if err != nil {
		fmt.Fprintln(stderr, "demo:", err)
		return 1
	}
	// The access log is written from the gateway's goroutines while this one prints the walk-through, so both go
	// through one lock.
	stdout = &lockedWriter{w: stdout}
	logOut := io.Discard
	if *verbose {
		logOut = stdout
	}
	gw, err := gateway.New(cfg, providers, slog.New(slog.NewJSONHandler(logOut, nil)))
	if err != nil {
		fmt.Fprintln(stderr, "demo:", err)
		return 1
	}
	gwLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(stderr, "demo:", err)
		return 1
	}
	base := "http://" + gwLn.Addr().String()
	done := make(chan struct{}, 2)
	go func() { _ = httpserve.Serve(ctx, mockLn, m, time.Second); done <- struct{}{} }()
	go func() { _ = httpserve.Serve(ctx, gwLn, gw, time.Second); done <- struct{}{} }()
	defer func() {
		stop()
		<-done
		<-done
	}()

	d := &demo{base: base, out: stdout, ctx: ctx}
	fmt.Fprintf(stdout, "llm-gateway demo: a mock provider and the gateway, both running in this process\n")
	fmt.Fprintf(stdout, "gateway %s, provider %s (no key, no account, no network)\n\n", base, mockURL)
	ok := d.run(m)
	if !ok {
		return 1
	}
	return 0
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

type demo struct {
	base string
	out  io.Writer
	ctx  context.Context
}

func (d *demo) call(method, path, key, body string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(d.ctx, method, d.base+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	return http.DefaultClient.Do(req)
}

func (d *demo) run(m *mock.Mock) bool {
	say := func(format string, a ...any) { fmt.Fprintf(d.out, format+"\n", a...) }
	fail := func(err error) bool { fmt.Fprintln(d.out, "demo failed:", err); return false }

	// 1. Models.
	resp, err := d.call(http.MethodGet, "/v1/models", demoKey, "")
	if err != nil {
		return fail(err)
	}
	var models struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	err = json.NewDecoder(resp.Body).Decode(&models)
	_ = resp.Body.Close()
	if err != nil {
		return fail(err)
	}
	var ids []string
	for _, x := range models.Data {
		ids = append(ids, x.ID)
	}
	say("1. models the team \"search\" may use: %s", strings.Join(ids, ", "))

	// 2. A plain request.
	start := time.Now()
	resp, err = d.call(http.MethodPost, "/v1/chat/completions", demoKey, `{"model":"smart","messages":[{"role":"user","content":"What does a gateway do?"}]}`)
	if err != nil {
		return fail(err)
	}
	var plain struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage chat.Usage `json:"usage"`
	}
	err = json.NewDecoder(resp.Body).Decode(&plain)
	_ = resp.Body.Close()
	if err != nil || len(plain.Choices) == 0 {
		return fail(fmt.Errorf("plain request: %v", err))
	}
	say("2. plain request: %d, answered by %s as model %s in %d ms", resp.StatusCode, resp.Header.Get("X-Gateway-Provider"), plain.Model, time.Since(start).Milliseconds())
	say("   %q", plain.Choices[0].Message.Content)
	say("   tokens: prompt %d, completion %d", plain.Usage.PromptTokens, plain.Usage.CompletionTokens)

	// 3. A streamed request.
	start = time.Now()
	resp, err = d.call(http.MethodPost, "/v1/chat/completions", demoKey, `{"model":"cheap","stream":true,"messages":[{"role":"user","content":"Stream this answer word by word."}]}`)
	if err != nil {
		return fail(err)
	}
	var first time.Duration
	var text bytes.Buffer
	sawDone, events := false, 0
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		data, found := strings.CutPrefix(sc.Text(), "data: ")
		if !found {
			continue
		}
		if data == "[DONE]" {
			sawDone = true
			break
		}
		events++
		var c struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(data), &c) == nil && len(c.Choices) > 0 && c.Choices[0].Delta.Content != "" {
			if first == 0 {
				first = time.Since(start)
			}
			text.WriteString(c.Choices[0].Delta.Content)
		}
	}
	_ = resp.Body.Close()
	say("3. streamed request: %d, %d events, ends with [DONE]: %v, first token after %d ms", resp.StatusCode, events, sawDone, first.Milliseconds())
	say("   %q", text.String())

	// 4. Things the gateway refuses.
	say("4. requests the gateway refuses:")
	for _, c := range []struct{ label, key, body string }{
		{"wrong key", "lgw-not-a-key", `{"model":"smart","messages":[{"role":"user","content":"hi"}]}`},
		{"model the team may not use", "lgw-demo-intern-key", `{"model":"smart","messages":[{"role":"user","content":"hi"}]}`},
		{"malformed request", demoKey, `{"model":"smart"}`},
	} {
		resp, err = d.call(http.MethodPost, "/v1/chat/completions", c.key, c.body)
		if err != nil {
			return fail(err)
		}
		var e struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		_ = resp.Body.Close()
		say("   %s: %d %s", c.label, resp.StatusCode, e.Error.Code)
	}
	say("   the provider saw %d chat requests, and none of the 3 refused ones", m.Stats().Requests)

	// 5. The provider goes down. Milestone 1 has one provider per model, so the client gets an honest error.
	m.SetFaults(mock.Faults{ErrorRate: 1, ErrorStatus: 503})
	resp, err = d.call(http.MethodPost, "/v1/chat/completions", demoKey, `{"model":"smart","messages":[{"role":"user","content":"anyone there?"}]}`)
	if err != nil {
		return fail(err)
	}
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&e)
	_ = resp.Body.Close()
	say("\n5. provider down: %d %s (one provider per model for now: fallback routing is the next milestone)", resp.StatusCode, e.Error.Code)
	return true
}
