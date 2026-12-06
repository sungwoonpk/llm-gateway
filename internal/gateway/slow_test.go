package gateway

import (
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
	"github.com/sungwoonpk/llm-gateway/internal/metrics"
	"github.com/sungwoonpk/llm-gateway/internal/mock"
	"github.com/sungwoonpk/llm-gateway/internal/provider"
	"github.com/sungwoonpk/llm-gateway/internal/router"
)

// slowChain is a gateway with a first provider that hangs and a second that is fine, and a slow_after on the first.
func slowChain(t *testing.T, slowAfter string, hedge bool) (*httptest.Server, *Gateway, *metrics.Metrics) {
	t.Helper()
	hang := httptest.NewServer(mock.New(mock.Options{Name: "mock1", Faults: mock.Faults{Hang: true}}))
	ok := httptest.NewServer(mock.New(mock.Options{Name: "mock2"}))
	t.Cleanup(hang.Close)
	t.Cleanup(ok.Close)

	field := ""
	if slowAfter != "" {
		field = fmt.Sprintf(`, "slow_after": %q, "hedge": %t`, slowAfter, hedge)
	}
	cfg, err := config.Parse([]byte(fmt.Sprintf(`{
		"routing": {"breaker_failures": 2, "breaker_open_for": "1m"},
		"providers": [
			{"name": "mock1", "base_url": "http://127.0.0.1:1", "request_timeout": "1500ms"%s},
			{"name": "mock2", "base_url": "http://127.0.0.1:1"}
		],
		"models": [{"alias": "smart", "targets": [{"provider": "mock1", "model": "a"}, {"provider": "mock2", "model": "b"}]}],
		"teams": [{"name": "team-a", "keys": [{"id": "a1", "sha256": %q}]}]
	}`, field, HashKey(keyA))))
	if err != nil {
		t.Fatal(err)
	}
	providers := map[string]chat.Provider{
		"mock1": provider.NewOpenAI(provider.OpenAIOptions{Name: "mock1", BaseURL: hang.URL + "/v1", RequestTimeout: 1500 * time.Millisecond, StreamIdleTimeout: 2 * time.Second}),
		"mock2": provider.NewOpenAI(provider.OpenAIOptions{Name: "mock2", BaseURL: ok.URL + "/v1", RequestTimeout: 2 * time.Second, StreamIdleTimeout: 2 * time.Second}),
	}
	gw, err := New(cfg, providers, slog.New(slog.NewJSONHandler(io.Discard, nil)), router.WithSleep(noSleep))
	if err != nil {
		t.Fatal(err)
	}
	m := metrics.New()
	gw.SetTelemetry(m, nil)
	srv := httptest.NewServer(gw)
	t.Cleanup(srv.Close)
	return srv, gw, m
}

func post(url string) (*http.Response, error) {
	req, _ := http.NewRequest(http.MethodPost, url+"/v1/chat/completions", strings.NewReader(ask))
	req.Header.Set("Authorization", "Bearer "+keyA)
	return http.DefaultClient.Do(req)
}

func TestAProviderThatHangsIsGivenUpOnAfterSlowAfterNotAfterTheTimeout(t *testing.T) {
	srv, gw, m := slowChain(t, "100ms", false)

	// Two requests go to the hanging provider and wait.
	var wg sync.WaitGroup
	type answer struct {
		status   int
		provider string
		took     time.Duration
	}
	early := make([]answer, 2)
	for i := range early {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			resp, err := post(srv.URL)
			if err != nil {
				t.Error(err)
				return
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			early[i] = answer{resp.StatusCode, resp.Header.Get("X-Gateway-Provider"), time.Since(start)}
		}()
	}

	// After slow_after the breaker is open, long before the 1.5 s timeout.
	deadline := time.Now().Add(1200 * time.Millisecond)
	for gw.Router().Status()["mock1"].State != router.Open {
		if time.Now().After(deadline) {
			t.Fatalf("the breaker is %v after 1.2 s; the two calls had waited 100 ms each", gw.Router().Status()["mock1"].State)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// A request that comes now does not wait for the hung ones: it goes straight to the second provider.
	start := time.Now()
	resp, err := post(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "mock2" || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("%d from %q after %v", resp.StatusCode, resp.Header.Get("X-Gateway-Provider"), time.Since(start))
	}

	// The two that were already waiting are still answered, by the second provider, once their own timeout is over.
	wg.Wait()
	for i, a := range early {
		if a.status != 200 || a.provider != "mock2" || a.took < 1400*time.Millisecond {
			t.Errorf("request %d: %+v", i, a)
		}
	}

	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if want := `llm_gateway_upstream_attempts_total{outcome="slow",provider="mock1"} 2`; !strings.Contains(rec.Body.String(), want) {
		t.Fatalf("the page lacks %s", want)
	}
}

func TestWithoutSlowAfterAHangingProviderCostsTheWholeTimeout(t *testing.T) {
	srv, gw, _ := slowChain(t, "", false)
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if resp, err := post(srv.URL); err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}()
	}
	time.Sleep(400 * time.Millisecond)
	if st := gw.Router().Status()["mock1"].State; st != router.Closed {
		t.Fatalf("the breaker is %v: nothing has failed yet, so it must not have moved", st)
	}
	wg.Wait()
}

func TestAHedgeAnswersWhileTheSlowProviderIsStillHanging(t *testing.T) {
	srv, gw, m := slowChain(t, "100ms", true)
	start := time.Now()
	resp, err := post(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	body := readAll(t, resp.Body)
	took := time.Since(start)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "mock2" || !strings.Contains(body, "mock2") {
		t.Fatalf("%d from %q: %s", resp.StatusCode, resp.Header.Get("X-Gateway-Provider"), body)
	}
	// The hanging provider's timeout is 1.5 s. The answer came from the hedge, shortly after slow_after.
	if took > 800*time.Millisecond {
		t.Fatalf("took %v: the request waited for the hanging provider", took)
	}
	if got := resp.Header.Get("X-Gateway-Attempts"); got != "2" {
		t.Fatalf("X-Gateway-Attempts = %q, want 2 (the slow call and its hedge)", got)
	}
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	page := rec.Body.String()
	for _, want := range []string{
		`llm_gateway_upstream_attempts_total{outcome="slow",provider="mock1"} 1`,
		`llm_gateway_upstream_attempts_total{outcome="hedge_lost",provider="mock1"} 1`,
		`llm_gateway_upstream_attempts_total{outcome="ok",provider="mock2"} 1`,
		`llm_gateway_fallbacks_total{model="smart",provider="mock2"} 1`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("the page lacks %s", want)
		}
	}
	_ = gw
}

func TestAHedgedStreamIsServedByTheProviderThatAnswered(t *testing.T) {
	srv, _, _ := slowChain(t, "100ms", true)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions", strings.NewReader(askStream))
	req.Header.Set("Authorization", "Bearer "+keyA)
	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body := readAll(t, resp.Body)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "mock2" || !strings.Contains(body, "[DONE]") || time.Since(start) > 800*time.Millisecond {
		t.Fatalf("%d from %q after %v: %s", resp.StatusCode, resp.Header.Get("X-Gateway-Provider"), time.Since(start), body)
	}
}
