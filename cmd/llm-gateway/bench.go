package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/config"
	"github.com/sungwoonpk/llm-gateway/internal/gateway"
	"github.com/sungwoonpk/llm-gateway/internal/loadgen"
)

// scenario is one way of reaching the same instant mock provider.
type scenario struct {
	name    string
	variant string // "" for a direct call to the mock
	url     string
	key     string
	model   string
	samples []loadgen.Sample   // pooled over the rounds
	rounds  [][]loadgen.Sample // the same, kept apart to show how much the rounds differ
	client  *http.Client
}

// add records one round: pooled with the others for the percentiles, and kept apart to show how much rounds differ.
func (sc *scenario) add(samples []loadgen.Sample) {
	sc.samples = append(sc.samples, samples...)
	sc.rounds = append(sc.rounds, samples)
}

// benchCmd measures what the gateway adds to a request. The same load goes to an instant mock provider directly and
// through the gateway in three configurations, and the difference between the two latency distributions is the
// gateway's own cost. The mock answers immediately, so almost all of the time that is left is the gateway.
func benchCmd(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("bench", flag.ContinueOnError)
	fs.SetOutput(stderr)
	rate := fs.Float64("rate", 500, "requests per second")
	duration := fs.Duration("duration", 5*time.Second, "length of one round")
	rounds := fs.Int("rounds", 3, "how many times each scenario is measured, interleaved with the others")
	warmup := fs.Duration("warmup", 2*time.Second, "how long each scenario is run before it is measured")
	quick := fs.Bool("quick", false, "a short run for checking that it works: 100 requests per second, one round of 2 seconds")
	maxP99 := fs.Duration("max-overhead-p99", 0, "exit with status 1 when the gateway adds more than this at p99 (0: only report)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *quick {
		*rate, *duration, *rounds, *warmup = 100, 2*time.Second, 1, time.Second
	}
	if !(*rate > 0) || *duration <= 0 || *rounds < 1 || *warmup < 0 {
		fmt.Fprintln(stderr, "bench: -rate and -duration must be above zero, -rounds at least 1")
		return 2
	}

	// The traces go to a receiver in this process that throws them away. It counts what arrives, to prove that the
	// scenario with tracing really exported something.
	var exported atomic.Int64
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		exported.Add(n)
		w.WriteHeader(http.StatusOK)
	}))
	defer sink.Close()

	// One stack for each way of running the gateway. Every mock is instant; the direct scenario uses the first.
	variants := []struct{ name, variant string }{
		{"gateway", "plain"},
		{"gateway, limits and budget", "limits"},
		{"gateway, limits, metrics and traces", "full"},
	}
	var stacks []*selfStack
	scenarios := []*scenario{{name: "direct to the mock", model: "mock-large"}}
	for _, v := range variants {
		stack, err := startSelf(ctx, selfOptions{
			Config: func(o, c string) string { return benchConfig(o, c, v.variant, sink.URL) },
			Setup: func(ctx context.Context, cfg *config.Config, gw *gateway.Gateway) (func(), error) {
				if v.variant == "plain" {
					return nil, nil
				}
				return startTelemetry(ctx, cfg, gw, slog.New(slog.DiscardHandler))
			},
		})
		if err != nil {
			fmt.Fprintln(stderr, "bench:", err)
			for _, s := range stacks {
				s.Stop()
			}
			return 1
		}
		stacks = append(stacks, stack)
		scenarios = append(scenarios, &scenario{name: v.name, variant: v.variant, url: "http://" + stack.GatewayAddr, key: loadKey, model: "bench"})
	}
	stopStacks := func() {
		for _, s := range stacks {
			s.Stop()
		}
		stacks = nil
	}
	defer stopStacks()
	scenarios[0].url = "http://" + stacks[0].OpenAIAddr

	fmt.Fprintf(stdout, "what the gateway adds to a request: %s %s/%s, %d CPUs, the load generator, the gateway and the mock all in one process\n",
		runtime.Version(), runtime.GOOS, runtime.GOARCH, runtime.NumCPU())
	fmt.Fprintf(stdout, "%g requests per second, %d rounds of %s per scenario after %s of warm-up, the mock answers at once\n\n", *rate, *rounds, *duration, *warmup)

	failed := false
	var worst time.Duration
	for _, stream := range []bool{false, true} {
		for _, sc := range scenarios {
			sc.samples, sc.rounds = nil, nil
			sc.client = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{MaxIdleConns: 256, MaxIdleConnsPerHost: 256}}
		}
		measure := func(sc *scenario, d time.Duration) ([]loadgen.Sample, error) {
			res, err := loadgen.Run(ctx, loadgen.Config{URL: sc.url + "/v1/chat/completions", Key: sc.key, Model: sc.model,
				Rate: *rate, Duration: d, Stream: stream, MaxTokens: 60, Client: sc.client})
			if err != nil {
				return nil, err
			}
			return res.Samples, nil
		}
		if *warmup > 0 {
			for _, sc := range scenarios {
				if _, err := measure(sc, *warmup); err != nil {
					fmt.Fprintln(stderr, "bench:", err)
					return 1
				}
			}
		}
		for r := 0; r < *rounds; r++ {
			// The order rotates, so that no scenario is always the one that runs right after a pause.
			for i := range scenarios {
				sc := scenarios[(i+r)%len(scenarios)]
				samples, err := measure(sc, *duration)
				if err != nil {
					fmt.Fprintln(stderr, "bench:", err)
					return 1
				}
				sc.add(samples)
			}
			if ctx.Err() != nil {
				fmt.Fprintln(stdout, "interrupted")
				return 1
			}
		}
		w, bad := reportBench(stdout, scenarios, stream)
		failed = failed || bad
		worst = max(worst, w)
	}
	// Stopping the stacks flushes the spans that are still waiting to be sent.
	stopStacks()
	if exported.Load() == 0 {
		fmt.Fprintln(stdout, "FAILED: tracing was on but the receiver got nothing, so the last scenario did not measure tracing")
		return 1
	}
	fmt.Fprintf(stdout, "the trace receiver got %d bytes of spans, so the last scenario did export them\n", exported.Load())
	if failed {
		fmt.Fprintln(stdout, "FAILED: some requests were not answered, so the numbers above are not a fair comparison")
		return 1
	}
	if *maxP99 > 0 && worst > *maxP99 {
		fmt.Fprintf(stdout, "FAILED: the gateway adds %s at p99, more than the %s allowed\n", loadgen.FormatDuration(worst), *maxP99)
		return 1
	}
	return 0
}

// reportBench prints one table and returns the largest overhead at p99 in it, and whether any request failed.
func reportBench(w io.Writer, scenarios []*scenario, stream bool) (worst time.Duration, failed bool) {
	title, field := "plain requests: time until the whole answer has arrived", func(s loadgen.Summary) (time.Duration, time.Duration, time.Duration) {
		return s.P50, s.P90, s.P99
	}
	if stream {
		title = "streamed requests: time to the first chunk (the first byte of the answer)"
		field = func(s loadgen.Summary) (time.Duration, time.Duration, time.Duration) {
			return s.TTFBP50, s.TTFBP90, s.TTFBP99
		}
	}
	fmt.Fprintln(w, title)
	table := func(heading string, pick func(loadgen.Summary) (time.Duration, time.Duration, time.Duration)) time.Duration {
		fmt.Fprintf(w, "%-38s %9s %9s %9s   %-28s %s\n", heading, "p50", "p90", "p99", "p99 of each round", "adds at p50 / p99")
		var base [3]time.Duration
		var worstP99 time.Duration
		for i, sc := range scenarios {
			sum := loadgen.Summarize(sc.samples)
			if sum.OK < sum.Total {
				failed = true
			}
			p50, p90, p99 := pick(sum)
			var perRound []string
			for _, r := range sc.rounds {
				_, _, rp99 := pick(loadgen.Summarize(r))
				perRound = append(perRound, loadgen.FormatDuration(rp99))
			}
			adds := ""
			if i == 0 {
				base = [3]time.Duration{p50, p90, p99}
			} else {
				adds = signed(p50-base[0]) + " / " + signed(p99-base[2])
				worstP99 = max(worstP99, p99-base[2])
			}
			note := ""
			if sum.OK < sum.Total {
				note = fmt.Sprintf("  (%d of %d not answered: %v)", sum.Total-sum.OK, sum.Total, sum.ByStatus)
			}
			fmt.Fprintf(w, "%-38s %9s %9s %9s   %-28s %s%s\n", sc.name, loadgen.FormatDuration(p50), loadgen.FormatDuration(p90),
				loadgen.FormatDuration(p99), strings.Join(perRound, " "), adds, note)
		}
		return worstP99
	}
	worst = table("scenario", field)
	if stream {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "streamed requests: time until the last chunk")
		worst = max(worst, table("scenario", func(s loadgen.Summary) (time.Duration, time.Duration, time.Duration) { return s.P50, s.P90, s.P99 }))
	}
	fmt.Fprintln(w)
	return worst, failed
}

// signed is a difference between two latencies. A negative one means the gateway looked faster than the direct call,
// which is noise, and is shown as it is rather than hidden.
func signed(d time.Duration) string {
	if d < 0 {
		return "-" + loadgen.FormatDuration(-d)
	}
	if d == 0 {
		return "0"
	}
	return "+" + loadgen.FormatDuration(d)
}

// benchConfig is the gateway of one scenario. Every variant has the same two providers behind one alias, with the
// instant mock first, so the chain is the one a real deployment would have.
func benchConfig(openaiAddr, claudeAddr, variant, otlp string) string {
	team := `{"name": "bench", "keys": [{"id": "bench", "sha256": %q}]}`
	obs := ""
	if variant != "plain" {
		team = `{"name": "bench", "limits": {"requests_per_minute": 600000000, "tokens_per_minute": 2000000000, "budget_usd": 1000000}, "keys": [{"id": "bench", "sha256": %q}]}`
	}
	if variant == "full" {
		obs = fmt.Sprintf(`"observability": {"metrics_listen": "127.0.0.1:0", "tracing": {"otlp_endpoint": %q, "service_name": "bench", "sample_ratio": 1}},`, otlp)
	}
	return fmt.Sprintf(`{
		%s
		"routing": {"breaker_failures": 5, "breaker_open_for": "5s"},
		"providers": [
			{"name": "mock-openai", "base_url": "http://%s/v1", "request_timeout": "10s", "stream_idle_timeout": "10s"},
			{"name": "mock-anthropic", "type": "anthropic", "base_url": "http://%s", "request_timeout": "10s", "stream_idle_timeout": "10s"}
		],
		"models": [{"alias": "bench", "targets": [
			{"provider": "mock-openai", "model": "mock-large", "price": {"input_per_million_usd": 2.5, "output_per_million_usd": 10}},
			{"provider": "mock-anthropic", "model": "mock-claude", "price": {"input_per_million_usd": 3, "output_per_million_usd": 15}}]}],
		"teams": [`+team+`]
	}`, obs, openaiAddr, claudeAddr, gateway.HashKey(loadKey))
}
