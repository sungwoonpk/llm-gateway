package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/mock"
)

func runLoadtest(t *testing.T, args ...string) (code int, out, errs string) {
	t.Helper()
	var o, e bytes.Buffer
	code = run(context.Background(), append([]string{"loadtest"}, args...), func(string) string { return "" }, &o, &e)
	return code, o.String(), e.String()
}

// phaseLine returns the line of the phase table that starts with name.
func phaseLine(t *testing.T, out, name string) string {
	t.Helper()
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, name+" ") {
			return l
		}
	}
	t.Fatalf("no phase %q in:\n%s", name, out)
	return ""
}

func TestLoadtestShowsTheSuccessRateHoldingWhileAProviderIsDown(t *testing.T) {
	code, out, errs := runLoadtest(t, "-self", "-rate", "40", "-duration", "3s", "-kill-at", "1s", "-restore-at", "2s", "-min-success", "0.99")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errs)
	}
	start, down, back := phaseLine(t, out, "start"), phaseLine(t, out, "provider down"), phaseLine(t, out, "provider back")
	for _, l := range []string{start, down, back} {
		if !strings.Contains(l, "100.0%") {
			t.Fatalf("every request should be answered:\n%s", out)
		}
	}
	// Before the outage the first provider answers alone. During it the second one does.
	if strings.Contains(start, "mock-anthropic") || !strings.Contains(start, "mock-openai 40") {
		t.Fatalf("%s", start)
	}
	if !regexp.MustCompile(`mock-anthropic 3\d|mock-anthropic 40`).MatchString(down) {
		t.Fatalf("the second provider should have taken the traffic: %s", down)
	}
	if !strings.Contains(out, "<- provider down") || !strings.Contains(out, "<- provider back") || !strings.Contains(out, "whole run: 120 requests, 120 answered (100.00%)") {
		t.Fatalf("%s", out)
	}
}

func TestLoadtestFailsWhenTheSuccessRateIsBelowTheBar(t *testing.T) {
	// An unknown model is refused (404) every time, so nothing is answered.
	code, out, _ := runLoadtest(t, "-self", "-model", "nope", "-rate", "20", "-duration", "1s", "-min-success", "0.99", "-no-timeline")
	if code != 1 || !strings.Contains(out, "FAILED: whole run") || !strings.Contains(out, "404") {
		t.Fatalf("exit %d\n%s", code, out)
	}
	if strings.Contains(out, "time   sent") {
		t.Fatalf("-no-timeline still printed the timeline:\n%s", out)
	}
	// Without a bar the same run only reports.
	if code, _, _ := runLoadtest(t, "-self", "-model", "nope", "-rate", "20", "-duration", "1s"); code != 0 {
		t.Fatalf("exit %d without -min-success", code)
	}
}

func TestLoadtestDrivesARunningGatewayAndPutsTheFaultsBack(t *testing.T) {
	stack, err := startSelf(context.Background(), selfOptions{
		OpenAI: mock.Faults{LatencyMs: 7, ChunkDelayMs: 1}, Claude: mock.Faults{LatencyMs: 9}, Config: func(o, c string) string { return loadtestConfig(o, c, 0, false) },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stack.Stop()

	code, out, errs := runLoadtest(t, "-url", "http://"+stack.GatewayAddr, "-key", loadKey, "-kill", "http://"+stack.OpenAIAddr,
		"-rate", "40", "-duration", "3s", "-stream", "-bucket", "500ms", "-min-success", "0.99")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errs)
	}
	if !strings.Contains(out, "streamed requests") || !strings.Contains(phaseLine(t, out, "provider down"), "mock-anthropic") {
		t.Fatalf("%s", out)
	}
	if got := strings.Count(out, "<-"); got != 2 {
		t.Fatalf("%d markers", got)
	}

	resp, err := http.Get("http://" + stack.OpenAIAddr + "/__mock/faults")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	var f mock.Faults
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	if f.ErrorRate != 0 || f.LatencyMs != 7 || f.ChunkDelayMs != 1 {
		t.Fatalf("the faults it had before were not put back: %s", b)
	}
}

func TestLoadtestSlowAfterShortensWhatAHangingProviderCosts(t *testing.T) {
	// The provider hangs, and the gateway waits 10 s for it. With slow_after the breaker opens after 300 ms, so only the
	// requests sent in that first moment wait, and the rest of the outage is answered at once.
	args := []string{"-self", "-rate", "40", "-duration", "6s", "-kill-at", "1s", "-restore-at", "5s", "-fault", `{"hang":true}`, "-no-timeline", "-slow-after", "300ms"}
	code, out, errs := runLoadtest(t, args...)
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errs)
	}
	down := phaseLine(t, out, "provider down")
	if !strings.Contains(down, "mock-anthropic") || !strings.Contains(down, "100.0%") {
		t.Fatalf("%s", down)
	}
	// Four seconds of outage at 40 a second is 160 requests. Only the first few (sent in the 300 ms before the breaker
	// opened) wait the 10 s, so the p50 of the phase is a normal answer and not ten seconds.
	if f := strings.Fields(down); len(f) < 7 || !strings.HasSuffix(f[5], "ms") {
		t.Fatalf("the median of the outage should be a normal answer, not the timeout:\n%s", down)
	}
}

// providerCalls reads the "calls the providers received ... N in all for M requests sent" line.
func providerCalls(t *testing.T, out string) (calls, sent int) {
	t.Helper()
	m := regexp.MustCompile(`(\d+) in all for (\d+) requests sent`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no line about the calls the providers received:\n%s", out)
	}
	if _, err := fmt.Sscan(m[1]+" "+m[2], &calls, &sent); err != nil {
		t.Fatal(err)
	}
	return calls, sent
}

func TestLoadtestHedgingCostsExtraCallsButNotMoreThanTheBudgetAllows(t *testing.T) {
	// The provider is healthy, and about half of its answers take longer than slow_after: those are the ones a hedge
	// duplicates. The retry budget (a tenth of the traffic) is what keeps the duplicates from becoming a storm.
	healthy := `{"latency_ms":40,"jitter_ms":20,"chunk_delay_ms":5}`
	_, plain, _ := runLoadtest(t, "-self", "-rate", "50", "-duration", "4s", "-fault", healthy, "-no-timeline", "-slow-after", "50ms")
	if calls, sent := providerCalls(t, plain); calls != sent {
		t.Fatalf("without hedging every request is one call: %d calls for %d requests", calls, sent)
	}
	_, hedged, _ := runLoadtest(t, "-self", "-rate", "50", "-duration", "4s", "-fault", healthy, "-no-timeline", "-slow-after", "50ms", "-hedge")
	calls, sent := providerCalls(t, hedged)
	if extra := calls - sent; extra <= 0 || extra > sent/5 {
		t.Fatalf("%d calls for %d requests: expected some duplicates, but fewer than a fifth\n%s", calls, sent, hedged)
	}
}

func TestLoadtestHedgingTakesTheTailOffAHangingProvider(t *testing.T) {
	args := []string{"-self", "-rate", "40", "-duration", "6s", "-kill-at", "1s", "-restore-at", "5s", "-fault", `{"hang":true}`, "-no-timeline", "-slow-after", "200ms", "-hedge"}
	code, out, errs := runLoadtest(t, args...)
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, out, errs)
	}
	down := phaseLine(t, out, "provider down")
	// Without hedging the p99 of this phase is the 10 s timeout, because requests were already waiting when the
	// breaker opened. With it, they are answered by the other provider after about slow_after.
	if f := strings.Fields(down); len(f) < 7 || !strings.HasSuffix(f[6], "ms") {
		t.Fatalf("the p99 of the outage should be milliseconds:\n%s", down)
	}
}

func TestLoadtestReportsAnEventThatCouldNotRun(t *testing.T) {
	// Nothing listens on the port, so the provider cannot be taken down; the gateway is not there either.
	code, out, _ := runLoadtest(t, "-url", "http://127.0.0.1:1", "-kill", "http://127.0.0.1:1", "-rate", "10", "-duration", "1500ms", "-kill-at", "300ms", "-restore-at", "900ms", "-no-timeline")
	if code != 1 || !strings.Contains(out, "event failed: provider down") || !strings.Contains(out, "event failed: provider back: nothing to restore") {
		t.Fatalf("exit %d\n%s", code, out)
	}
}

func TestLoadtestRefusesNonsense(t *testing.T) {
	for _, args := range [][]string{
		{"-min-success", "1.5"}, {"-bucket", "0s"}, {"-fault", "{nope"}, {"-rate", "0"},
		{"-kill", "http://127.0.0.1:1", "-duration", "10s", "-kill-at", "8s", "-restore-at", "4s"},
		{"-hedge"}, {"-self", "-hedge"}, {"-no-such-flag"},
	} {
		start := time.Now()
		if code, _, _ := runLoadtest(t, args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
		if time.Since(start) > 2*time.Second {
			t.Errorf("%v: should be refused before anything is sent", args)
		}
	}
}
