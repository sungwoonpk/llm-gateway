package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/gateway"
	"github.com/sungwoonpk/llm-gateway/internal/loadgen"
	"github.com/sungwoonpk/llm-gateway/internal/mock"
)

const (
	loadKey         = "lgw-loadtest-key-not-a-secret"
	defaultKillBody = `{"error_rate":1,"error_status":503}`
)

// loadtestCmd sends a steady load, takes a provider down part of the way through and brings it back, and prints how
// the success rate and the latency moved. With -self it starts everything it needs in this process; otherwise it
// drives a gateway that is already running, and the mock provider named by -kill.
func loadtestCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("loadtest", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var stack *selfStack
	self := fs.Bool("self", false, "start two mock providers and a gateway in this process and test those")
	url := fs.String("url", "http://127.0.0.1:8080", "base URL of the gateway (ignored with -self)")
	key := fs.String("key", "", "API key to send (ignored with -self)")
	model := fs.String("model", "smart", "model alias to ask for")
	rate := fs.Float64("rate", 50, "requests per second")
	duration := fs.Duration("duration", 30*time.Second, "how long to send")
	stream := fs.Bool("stream", false, "ask for streamed answers")
	kill := fs.String("kill", "", "base URL of the mock provider to take down, for example http://127.0.0.1:9001 (set by -self)")
	killAt := fs.Duration("kill-at", 0, "when to take it down (default: a third of the way in)")
	restoreAt := fs.Duration("restore-at", 0, "when to bring it back (default: two thirds of the way in)")
	fault := fs.String("fault", defaultKillBody, "the faults to put on the provider while it is down, as JSON")
	bucket := fs.Duration("bucket", time.Second, "width of one line of the timeline")
	slowAfter := fs.Duration("slow-after", 0, "with -self: the slow_after of both providers, 0 for off (see docs/routing.md)")
	hedge := fs.Bool("hedge", false, "with -self and -slow-after: also start the next provider when a call turns slow (see docs/routing.md)")
	noTimeline := fs.Bool("no-timeline", false, "print only the phases")
	minSuccess := fs.Float64("min-success", 0, "exit with status 1 when the success rate of the whole run or of any phase is below this, between 0 and 1")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *minSuccess < 0 || *minSuccess > 1 {
		fmt.Fprintln(stderr, "loadtest: -min-success must be between 0 and 1")
		return 2
	}
	if *bucket <= 0 {
		fmt.Fprintln(stderr, "loadtest: -bucket must be above zero")
		return 2
	}
	if !json.Valid([]byte(*fault)) {
		fmt.Fprintln(stderr, "loadtest: -fault is not valid JSON")
		return 2
	}
	if *killAt == 0 {
		*killAt = *duration / 3
	}
	if *restoreAt == 0 {
		*restoreAt = *duration * 2 / 3
	}
	if *hedge && *slowAfter <= 0 {
		fmt.Fprintln(stderr, "loadtest: -hedge needs -slow-after")
		return 2
	}
	if *kill != "" && !(*killAt < *restoreAt && *restoreAt < *duration) {
		fmt.Fprintln(stderr, "loadtest: need -kill-at before -restore-at before -duration")
		return 2
	}

	target := strings.TrimRight(*url, "/")
	name := "the provider"
	apiKey := *key
	if *self {
		var err error
		stack, err = startSelf(ctx, selfOptions{
			OpenAI: mock.Faults{LatencyMs: 40, JitterMs: 20, ChunkDelayMs: 5},
			Claude: mock.Faults{LatencyMs: 60, JitterMs: 20, ChunkDelayMs: 5},
			Config: func(o, c string) string { return loadtestConfig(o, c, *slowAfter, *hedge) },
		})
		if err != nil {
			fmt.Fprintln(stderr, "loadtest:", err)
			return 1
		}
		defer stack.Stop()
		target, apiKey, name = "http://"+stack.GatewayAddr, loadKey, "mock-openai"
		*kill = "http://" + stack.OpenAIAddr
		fmt.Fprintf(stdout, "%s (in this process, no key, no account, no network)\n", stack)
	}

	cfg := loadgen.Config{URL: target + "/v1/chat/completions", Key: apiKey, Model: *model, Rate: *rate, Duration: *duration, Stream: *stream, MaxTokens: 60}
	if *kill != "" {
		admin := &mockAdmin{base: strings.TrimRight(*kill, "/"), client: &http.Client{Timeout: 5 * time.Second}}
		cfg.Events = []loadgen.Event{
			{At: *killAt, Label: "provider down", Do: func(ctx context.Context) error { return admin.take(ctx, []byte(*fault)) }},
			{At: *restoreAt, Label: "provider back", Do: admin.restore},
		}
	}

	mode := "plain"
	if *stream {
		mode = "streamed"
	}
	fmt.Fprintf(stdout, "sending %g %s requests per second for %s to %s, model %q\n", *rate, mode, *duration, target, *model)
	if *kill != "" {
		fmt.Fprintf(stdout, "  %s: %s goes down (%s), %s: it comes back\n", killAt.Round(time.Millisecond), name, *fault, restoreAt.Round(time.Millisecond))
	}
	fmt.Fprintln(stdout)

	res, err := loadgen.Run(ctx, cfg)
	if err != nil {
		fmt.Fprintln(stderr, "loadtest:", err)
		return 2
	}
	if !*noTimeline {
		loadgen.WriteTimeline(stdout, loadgen.Buckets(res.Samples, *bucket, res.Span), *bucket, res.Markers)
		fmt.Fprintln(stdout)
	}
	phases := loadgen.Phases(res.Samples, res.Markers, res.Span)
	loadgen.WritePhases(stdout, phases)
	all := loadgen.Summarize(res.Samples)
	fmt.Fprintf(stdout, "\nwhole run: %d requests, %d answered (%.2f%%), p50 %s, p90 %s, p99 %s, max %s\n", all.Total, all.OK, all.SuccessRate()*100,
		loadgen.FormatDuration(all.P50), loadgen.FormatDuration(all.P90), loadgen.FormatDuration(all.P99), loadgen.FormatDuration(all.Max))
	if all.OK < all.Total {
		fmt.Fprintf(stdout, "not answered: %v\n", all.ByStatus)
	}
	if stack != nil {
		// What the providers received is what the gateway cost them: retries and hedges show up as calls beyond the
		// requests sent.
		o, c := stack.OpenAI.Stats().Requests, stack.Claude.Stats().Requests
		fmt.Fprintf(stdout, "calls the providers received: mock-openai %d, mock-anthropic %d, %d in all for %d requests sent\n", o, c, o+c, all.Total)
	}
	if res.Saturated > 0 {
		fmt.Fprintf(stdout, "the generator could not send %d requests (too many in flight): lower -rate\n", res.Saturated)
	}
	for _, e := range res.EventErrors {
		fmt.Fprintln(stdout, "event failed:", e)
	}
	if ctx.Err() != nil {
		fmt.Fprintln(stdout, "interrupted: the numbers cover the requests sent so far")
	}

	code := 0
	if len(res.EventErrors) > 0 {
		code = 1
	}
	if *minSuccess > 0 {
		for _, p := range append([]loadgen.Phase{{Name: "whole run", Summary: all}}, phases...) {
			if p.Total > 0 && p.SuccessRate() < *minSuccess {
				fmt.Fprintf(stdout, "FAILED: %s: success rate %.2f%% is below %.2f%%\n", p.Name, p.SuccessRate()*100, *minSuccess*100)
				code = 1
			}
		}
	}
	return code
}

// loadtestConfig is the gateway the load test starts for itself: two providers behind one alias, with a team whose
// limits are far above the load, so the limiter is in the path without ever refusing.
func loadtestConfig(openaiAddr, claudeAddr string, slowAfter time.Duration, hedge bool) string {
	slow := ""
	if slowAfter > 0 {
		slow = fmt.Sprintf(`, "slow_after": %q, "hedge": %t`, slowAfter.String(), hedge)
	}
	return fmt.Sprintf(`{
		"routing": {"breaker_failures": 5, "breaker_open_for": "5s", "backoff_initial": "20ms", "backoff_max": "100ms"},
		"providers": [
			{"name": "mock-openai", "base_url": "http://%s/v1", "request_timeout": "10s", "stream_idle_timeout": "10s"%s},
			{"name": "mock-anthropic", "type": "anthropic", "base_url": "http://%s", "request_timeout": "10s", "stream_idle_timeout": "10s"%s}
		],
		"models": [{"alias": "smart", "targets": [
			{"provider": "mock-openai", "model": "mock-large", "price": {"input_per_million_usd": 2.5, "output_per_million_usd": 10}},
			{"provider": "mock-anthropic", "model": "mock-claude", "price": {"input_per_million_usd": 3, "output_per_million_usd": 15}}]}],
		"teams": [{"name": "load", "limits": {"requests_per_minute": 6000000, "tokens_per_minute": 2000000000, "budget_usd": 1000000},
			"keys": [{"id": "loadtest", "sha256": %q}]}]
	}`, openaiAddr, slow, claudeAddr, slow, gateway.HashKey(loadKey))
}

// mockAdmin changes the faults of a running mock provider over HTTP, the same way whoever runs the stack would.
type mockAdmin struct {
	base   string
	client *http.Client

	// take and restore run on the load generator's event goroutines, so a restore that starts while a slow take is
	// still going must wait for it and find what it saved.
	mu     sync.Mutex
	before []byte // the faults the mock had before it was taken down
}

func (m *mockAdmin) do(ctx context.Context, method string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, m.base+"/__mock/faults", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s %s/__mock/faults: %s: %s", method, m.base, resp.Status, strings.TrimSpace(string(b)))
	}
	return b, nil
}

// take remembers the mock's faults and replaces them.
func (m *mockAdmin) take(ctx context.Context, faults []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	before, err := m.do(ctx, http.MethodGet, nil)
	if err != nil {
		return err
	}
	m.before = before
	_, err = m.do(ctx, http.MethodPut, faults)
	return err
}

// restore puts back what take found.
func (m *mockAdmin) restore(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.before == nil {
		return errors.New("nothing to restore: the provider was never taken down")
	}
	_, err := m.do(ctx, http.MethodPut, m.before)
	return err
}
