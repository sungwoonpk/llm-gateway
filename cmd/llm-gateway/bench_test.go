package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/config"
	"github.com/sungwoonpk/llm-gateway/internal/loadgen"
)

func runBench(t *testing.T, args ...string) (code int, out, errs string) {
	t.Helper()
	var o, e bytes.Buffer
	code = run(context.Background(), append([]string{"bench"}, args...), func(string) string { return "" }, &o, &e)
	return code, o.String(), e.String()
}

var quickBench = []string{"-rate", "100", "-duration", "300ms", "-rounds", "2", "-warmup", "0"}

func TestBenchComparesTheGatewayWithACallStraightToTheMock(t *testing.T) {
	code, out, errs := runBench(t, quickBench...)
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errs)
	}
	for _, want := range []string{
		"plain requests: time until the whole answer has arrived",
		"streamed requests: time to the first chunk",
		"streamed requests: time until the last chunk",
		"direct to the mock", "gateway, limits and budget", "gateway, limits, metrics and traces", "adds at p50 / p99",
		"bytes of spans, so the last scenario did export them",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	// Three tables, four scenarios each, two rounds measured for each of them.
	if got := strings.Count(out, "direct to the mock"); got != 3 {
		t.Errorf("%d tables, want 3", got)
	}
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "gateway ") && !strings.Contains(l, "+") && !strings.Contains(l, "-") {
			t.Errorf("a gateway row shows no overhead: %q", l)
		}
	}
}

func TestBenchCanFailTheRunWhenTheOverheadIsTooHigh(t *testing.T) {
	// No real gateway adds less than a nanosecond at p99 over a call straight to the mock. (The test above is the
	// run that passes with no limit set.)
	code, out, _ := runBench(t, append(quickBench, "-max-overhead-p99", "1ns")...)
	if code != 1 || !strings.Contains(out, "FAILED: the gateway adds") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestBenchRefusesNonsense(t *testing.T) {
	for _, args := range [][]string{{"-rate", "0"}, {"-rounds", "0"}, {"-duration", "0s"}, {"-warmup", "-1s"}, {"-nope"}} {
		start := time.Now()
		if code, _, _ := runBench(t, args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
		if time.Since(start) > time.Second {
			t.Errorf("%v: should be refused at once", args)
		}
	}
}

func TestEachBenchScenarioIsConfiguredAsItsNameSays(t *testing.T) {
	parse := func(variant string) *config.Config {
		t.Helper()
		cfg, err := config.Parse([]byte(benchConfig("127.0.0.1:1", "127.0.0.1:2", variant, "http://127.0.0.1:3")))
		if err != nil {
			t.Fatalf("%s: %v", variant, err)
		}
		return cfg
	}
	plain, limits, full := parse("plain"), parse("limits"), parse("full")
	if plain.Teams[0].Limits != nil || plain.Observability.MetricsListen != "" || plain.Observability.Tracing != nil {
		t.Errorf("plain has more than the bare gateway: %+v", plain)
	}
	if l := limits.Teams[0].Limits; l == nil || l.RequestsPerMinute == 0 || l.TokensPerMinute == 0 || l.BudgetUSD == 0 {
		t.Errorf("limits must switch on all three limits: %+v", limits.Teams[0].Limits)
	}
	if limits.Observability.MetricsListen != "" || limits.Observability.Tracing != nil {
		t.Errorf("limits must not also have telemetry")
	}
	if full.Teams[0].Limits == nil || full.Observability.MetricsListen == "" || full.Observability.Tracing == nil || *full.Observability.Tracing.SampleRatio != 1 {
		t.Errorf("full must have limits, metrics and every request traced: %+v", full.Observability)
	}
}

func TestSignedShowsNegativeDifferences(t *testing.T) {
	for d, want := range map[time.Duration]string{0: "0", 300 * time.Microsecond: "+300µs", -2 * time.Millisecond: "-2.0ms"} {
		if got := signed(d); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
}

func answered(n int, latency time.Duration) []loadgen.Sample {
	var s []loadgen.Sample
	for range n {
		s = append(s, loadgen.Sample{Status: 200, Latency: latency, TTFB: latency / 2})
	}
	return s
}

func TestTheReportCountsAndPoolsEveryRound(t *testing.T) {
	direct, gw := &scenario{name: "direct to the mock"}, &scenario{name: "gateway"}
	// The tail is slower than the middle, and by a different amount for each, so that p50 and p99 can be told apart.
	for range 2 {
		direct.add(append(answered(90, time.Millisecond), answered(10, 5*time.Millisecond)...))
		gw.add(append(answered(90, 3*time.Millisecond), answered(10, 9*time.Millisecond)...))
	}
	if len(gw.samples) != 200 || len(gw.rounds) != 2 {
		t.Fatalf("%d samples in %d rounds, want all of both", len(gw.samples), len(gw.rounds))
	}
	var out bytes.Buffer
	worst, failed := reportBench(&out, []*scenario{direct, gw}, false)
	if failed || worst != 4*time.Millisecond || !strings.Contains(out.String(), "+2.0ms / +4.0ms") {
		t.Fatalf("worst %v, failed %v\n%s", worst, failed, out.String())
	}
	if got := strings.Count(out.String(), "9.0ms 9.0ms"); got != 1 {
		t.Fatalf("the p99 of each round should be listed:\n%s", out.String())
	}
}

func TestTheReportFlagsRequestsThatWereNotAnswered(t *testing.T) {
	direct, gw := &scenario{name: "direct to the mock"}, &scenario{name: "gateway"}
	direct.add(answered(50, time.Millisecond))
	gw.add(append(answered(48, time.Millisecond), loadgen.Sample{Status: 503}, loadgen.Sample{Err: "connection refused"}))
	var out bytes.Buffer
	if _, failed := reportBench(&out, []*scenario{direct, gw}, false); !failed || !strings.Contains(out.String(), "2 of 50 not answered") {
		t.Fatalf("failed %v\n%s", failed, out.String())
	}
}
