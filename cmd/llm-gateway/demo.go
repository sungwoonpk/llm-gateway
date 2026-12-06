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

	"github.com/sungwoonpk/llm-gateway/internal/config"
	"github.com/sungwoonpk/llm-gateway/internal/gateway"
	"github.com/sungwoonpk/llm-gateway/internal/httpserve"
	"github.com/sungwoonpk/llm-gateway/internal/mock"
	"github.com/sungwoonpk/llm-gateway/internal/provider"
)

const (
	demoKey       = "lgw-demo-key-not-a-secret"
	demoTrialKey  = "lgw-demo-trial-key"
	demoCappedKey = "lgw-demo-capped-key"
	demoOpenFor   = time.Second
)

// demoCmd starts two mock providers and a gateway inside this process, on free local ports, and walks through what the
// gateway does, an outage included. It needs no configuration, no key and no network.
func demoCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("demo", flag.ContinueOnError)
	fs.SetOutput(stderr)
	verbose := fs.Bool("logs", false, "also print the gateway's access log")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	out := &lockedWriter{w: stdout}

	// A little latency and a pause between words, so that streaming is visible and the timings are not all zero.
	openai := mock.New(mock.Options{Name: "mock-openai", Faults: mock.Faults{LatencyMs: 40, ChunkDelayMs: 15}})
	claude := mock.New(mock.Options{Name: "mock-anthropic", Faults: mock.Faults{LatencyMs: 40, ChunkDelayMs: 15}})
	lnOpenAI, err1 := net.Listen("tcp", "127.0.0.1:0")
	lnClaude, err2 := net.Listen("tcp", "127.0.0.1:0")
	lnGateway, err3 := net.Listen("tcp", "127.0.0.1:0")
	for _, err := range []error{err1, err2, err3} {
		if err != nil {
			fmt.Fprintln(stderr, "demo:", err)
			return 1
		}
	}

	cfg, err := config.Parse([]byte(fmt.Sprintf(`{
		"routing": {"breaker_failures": 3, "breaker_open_for": %q, "backoff_initial": "10ms", "backoff_max": "50ms"},
		"providers": [
			{"name": "mock-openai", "base_url": "http://%s/v1", "request_timeout": "10s", "stream_idle_timeout": "10s"},
			{"name": "mock-anthropic", "type": "anthropic", "base_url": "http://%s", "request_timeout": "10s", "stream_idle_timeout": "10s"}
		],
		"models": [
			{"alias": "smart", "targets": [{"provider": "mock-openai", "model": "mock-large"}, {"provider": "mock-anthropic", "model": "mock-claude"}]},
			{"alias": "cheap", "targets": [{"provider": "mock-openai", "model": "mock-small", "price": {"input_per_million_usd": 0.15, "output_per_million_usd": 0.6}}]}
		],
		"teams": [
			{"name": "search", "keys": [{"id": "demo", "sha256": %q}]},
			{"name": "interns", "models": ["cheap"], "keys": [{"id": "demo-intern", "sha256": %q}]},
			{"name": "trial", "models": ["cheap"], "limits": {"requests_per_minute": 3}, "keys": [{"id": "demo-trial", "sha256": %q}]},
			{"name": "capped", "models": ["cheap"], "limits": {"budget_usd": 0.00005}, "keys": [{"id": "demo-capped", "sha256": %q}]}
		]
	}`, demoOpenFor.String(), lnOpenAI.Addr(), lnClaude.Addr(), gateway.HashKey(demoKey), gateway.HashKey("lgw-demo-intern-key"),
		gateway.HashKey(demoTrialKey), gateway.HashKey(demoCappedKey))))
	if err != nil {
		fmt.Fprintln(stderr, "demo:", err)
		return 1
	}
	providers, err := provider.Build(cfg.Providers, func(string) string { return "" })
	if err != nil {
		fmt.Fprintln(stderr, "demo:", err)
		return 1
	}

	// The access log is written from the gateway's goroutines while this one prints the walk-through, so both go
	// through one lock. The demo also reads each request's route back out of its log line.
	tap := &logTap{}
	var logOut io.Writer = tap
	if *verbose {
		logOut = io.MultiWriter(tap, out)
	}
	gw, err := gateway.New(cfg, providers, slog.New(slog.NewJSONHandler(logOut, nil)))
	if err != nil {
		fmt.Fprintln(stderr, "demo:", err)
		return 1
	}

	done := make(chan struct{}, 3)
	for _, s := range []struct {
		ln net.Listener
		h  http.Handler
	}{{lnOpenAI, openai}, {lnClaude, claude}, {lnGateway, gw}} {
		go func() { _ = httpserve.Serve(ctx, s.ln, s.h, time.Second); done <- struct{}{} }()
	}
	defer func() {
		stop()
		for i := 0; i < 3; i++ {
			<-done
		}
	}()

	d := &demo{base: "http://" + lnGateway.Addr().String(), out: out, ctx: ctx, tap: tap, gw: gw, openai: openai, claude: claude}
	fmt.Fprintf(out, "llm-gateway demo: two mock providers and the gateway, all running in this process\n")
	fmt.Fprintf(out, "gateway %s, mock-openai %s, mock-anthropic %s (no key, no account, no network)\n\n", d.base, lnOpenAI.Addr(), lnClaude.Addr())
	if !d.run() {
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

// logTap keeps the access log lines the gateway writes, so that the demo can show how a request was routed. Other log
// lines, such as a circuit breaker changing state, are not requests and are not kept.
type logTap struct {
	mu    sync.Mutex
	lines []string
}

func (t *logTap) Write(p []byte) (int, error) {
	var rec struct {
		Msg string `json:"msg"`
	}
	if json.Unmarshal(p, &rec) == nil && rec.Msg == "request" {
		t.mu.Lock()
		t.lines = append(t.lines, strings.TrimSpace(string(p)))
		t.mu.Unlock()
	}
	return len(p), nil
}

// route waits for the access log line of the n-th request (counting from 1) and returns the chain of attempts in it.
func (t *logTap) route(n int) string {
	for i := 0; i < 200; i++ {
		t.mu.Lock()
		var line string
		if len(t.lines) >= n {
			line = t.lines[n-1]
		}
		t.mu.Unlock()
		if line != "" {
			var rec struct {
				Attempts []string `json:"attempts"`
			}
			_ = json.Unmarshal([]byte(line), &rec)
			return strings.Join(rec.Attempts, " > ")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return "?"
}

type demo struct {
	base           string
	out            io.Writer
	ctx            context.Context
	tap            *logTap
	gw             *gateway.Gateway
	openai, claude *mock.Mock
	sent           int // requests sent so far, which is how the access log lines are matched to them
	openaiBefore9  int64
}

type outcome struct {
	status     int
	provider   string
	code       string
	retryAfter string
	text       string
	route      string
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

// ask sends one plain chat request and reports how it went.
func (d *demo) ask(model, key, content string) (outcome, error) {
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}]}`, model, content)
	resp, err := d.call(http.MethodPost, "/v1/chat/completions", key, body)
	if err != nil {
		return outcome{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var v struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&v)
	d.sent++
	o := outcome{status: resp.StatusCode, provider: resp.Header.Get("X-Gateway-Provider"), code: v.Error.Code, retryAfter: resp.Header.Get("Retry-After"), route: d.tap.route(d.sent)}
	if len(v.Choices) > 0 {
		o.text = v.Choices[0].Message.Content
	}
	return o, nil
}

func (o outcome) String() string {
	switch {
	case o.status == 200:
		return fmt.Sprintf("200 from %s via %s", o.provider, o.route)
	case o.retryAfter != "":
		return fmt.Sprintf("%d %s, retry after %s s (%s)", o.status, o.code, o.retryAfter, o.route)
	}
	return fmt.Sprintf("%d %s via %s", o.status, o.code, o.route)
}

func (d *demo) breaker(name string) string { return d.gw.Router().Status()[name].State.String() }

func (d *demo) run() bool {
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
	d.sent++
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
	o, err := d.ask("smart", demoKey, "What does a gateway do?")
	if err != nil {
		return fail(err)
	}
	say("2. plain request: %s in %d ms", o, time.Since(start).Milliseconds())
	say("   %q", o.text)

	// 3. A streamed request.
	start = time.Now()
	resp, err = d.call(http.MethodPost, "/v1/chat/completions", demoKey, `{"model":"cheap","stream":true,"messages":[{"role":"user","content":"Stream this answer word by word."}]}`)
	if err != nil {
		return fail(err)
	}
	d.sent++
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
	for _, c := range []struct{ label, key, model string }{
		{"wrong key", "lgw-not-a-key", "smart"},
		{"model the team may not use", "lgw-demo-intern-key", "smart"},
		{"malformed request", demoKey, ""},
	} {
		body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}]}`, c.model)
		if c.model == "" {
			body = `{"model":"smart"}`
		}
		resp, err = d.call(http.MethodPost, "/v1/chat/completions", c.key, body)
		if err != nil {
			return fail(err)
		}
		d.sent++
		var e struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&e)
		_ = resp.Body.Close()
		say("   %s: %d %s", c.label, resp.StatusCode, e.Error.Code)
	}
	say("   the providers saw %d chat requests between them, and none of the 3 refused ones", d.openai.Stats().Requests+d.claude.Stats().Requests)

	// 5. The first provider of "smart" goes down.
	say("\n5. mock-openai goes down (every call answers 503). \"smart\" is mock-openai first, mock-anthropic second:")
	d.openai.SetFaults(mock.Faults{ErrorRate: 1, ErrorStatus: 503})
	before := d.openai.Stats().Requests
	for i := 1; i <= 4; i++ {
		o, err = d.ask("smart", demoKey, fmt.Sprintf("question %d", i))
		if err != nil {
			return fail(err)
		}
		say("   request %d: %s", i, o)
	}
	say("   circuit breaker of mock-openai: %s", d.breaker("mock-openai"))
	say("   mock-openai was asked %d times in all, and the last 2 requests never reached it", d.openai.Stats().Requests-before)

	// 6. A stream during the outage.
	resp, err = d.call(http.MethodPost, "/v1/chat/completions", demoKey, `{"model":"smart","stream":true,"messages":[{"role":"user","content":"and a stream, during the outage"}]}`)
	if err != nil {
		return fail(err)
	}
	d.sent++
	sawDone = false
	var streamText bytes.Buffer
	sc = bufio.NewScanner(resp.Body)
	for sc.Scan() {
		data, found := strings.CutPrefix(sc.Text(), "data: ")
		if found && data == "[DONE]" {
			sawDone = true
		}
		var c struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if found && json.Unmarshal([]byte(data), &c) == nil && len(c.Choices) > 0 {
			streamText.WriteString(c.Choices[0].Delta.Content)
		}
	}
	_ = resp.Body.Close()
	say("6. streamed request during the outage: %d from %s, ends with [DONE]: %v", resp.StatusCode, resp.Header.Get("X-Gateway-Provider"), sawDone)
	say("   %q (Anthropic events, translated to OpenAI chunks)", streamText.String())

	// 7. The provider recovers.
	d.openai.SetFaults(mock.Faults{})
	say("\n7. mock-openai recovers. The breaker waits %s, then lets one request through to find out:", demoOpenFor)
	time.Sleep(demoOpenFor + 100*time.Millisecond)
	o, err = d.ask("smart", demoKey, "is it back?")
	if err != nil {
		return fail(err)
	}
	say("   request: %s", o)
	say("   circuit breaker of mock-openai: %s", d.breaker("mock-openai"))

	// 8. Everything is down.
	say("\n8. both providers go down:")
	d.openai.SetFaults(mock.Faults{ErrorRate: 1, ErrorStatus: 500})
	d.claude.SetFaults(mock.Faults{ErrorRate: 1, ErrorStatus: 502})
	for i := 1; i <= 3; i++ {
		o, err = d.ask("smart", demoKey, fmt.Sprintf("anyone there? %d", i))
		if err != nil {
			return fail(err)
		}
		say("   request %d: %s", i, o)
	}

	// 9. A rate limit.
	d.openai.SetFaults(mock.Faults{})
	d.claude.SetFaults(mock.Faults{})
	time.Sleep(demoOpenFor + 100*time.Millisecond) // the breakers let a probe through again
	for _, model := range []string{"cheap", "smart"} {
		if _, err := d.ask(model, demoKey, "are you back?"); err != nil {
			return fail(err)
		}
	}
	d.openaiBefore9 = d.openai.Stats().Requests
	say("\n9. team \"trial\" may send 3 requests a minute, and sends 5 at once:")
	for i := 1; i <= 5; i++ {
		r, err := d.askLimited(demoTrialKey, "")
		if err != nil {
			return fail(err)
		}
		say("   request %d: %s", i, r)
	}
	say("   the provider saw %d of them: a refused request never reaches it", d.openai.Stats().Requests-d.openaiBefore9)

	// 10. A budget.
	say("\n10. team \"capped\" has $0.00005 a day. Each request reserves its worst case up front and is charged what it used,")
	say("    at the price of the provider that answered ($0.15 and $0.60 per million tokens here):")
	for i := 1; i <= 8; i++ {
		r, err := d.askLimited(demoCappedKey, `"max_tokens": 40,`)
		if err != nil {
			return fail(err)
		}
		say("    request %d: %s", i, r)
		if r.status != http.StatusOK {
			say("    refused although the budget is not spent yet: the worst case of one more request no longer fits")
			break
		}
	}
	return true
}

type limitedOutcome struct {
	status    int
	code      string
	remaining string // requests left in the minute, or dollars left in the period
	retry     string
	noRetry   bool
}

func (o limitedOutcome) String() string {
	switch {
	case o.status == http.StatusOK && o.remaining != "":
		return fmt.Sprintf("200, %s", o.remaining)
	case o.status == http.StatusOK:
		return "200"
	case o.noRetry:
		return fmt.Sprintf("%d %s (X-Should-Retry: false, the budget starts again tomorrow)", o.status, o.code)
	case o.retry != "":
		return fmt.Sprintf("%d %s, retry after %s s", o.status, o.code, o.retry)
	}
	return fmt.Sprintf("%d %s", o.status, o.code)
}

// askLimited sends one request for the "cheap" model and reads what the limit headers say.
func (d *demo) askLimited(key, extra string) (limitedOutcome, error) {
	body := `{"model":"cheap",` + extra + `"messages":[{"role":"user","content":"Say something short."}]}`
	resp, err := d.call(http.MethodPost, "/v1/chat/completions", key, body)
	if err != nil {
		return limitedOutcome{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&e)
	d.sent++
	o := limitedOutcome{status: resp.StatusCode, code: e.Error.Code, retry: resp.Header.Get("Retry-After"), noRetry: resp.Header.Get("X-Should-Retry") == "false"}
	if n := resp.Header.Get("X-RateLimit-Remaining-Requests"); n != "" {
		o.remaining = n + " left this minute"
	}
	if usd := resp.Header.Get("X-Budget-Remaining-Usd"); usd != "" {
		o.remaining = "$" + usd + " left after this request's reservation"
	}
	return o, nil
}
