package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/chat"
	"github.com/sungwoonpk/llm-gateway/internal/config"
	"github.com/sungwoonpk/llm-gateway/internal/limiter"
	"github.com/sungwoonpk/llm-gateway/internal/mock"
	"github.com/sungwoonpk/llm-gateway/internal/provider"
)

// limited is a gateway whose team-a has the given limits and whose team-b has none, in front of one mock whose models
// are priced at 100 dollars per million prompt tokens and 200 per million answer tokens. A token then costs 100 or
// 200 millionths of a dollar, which keeps the sums in these tests easy to follow.
type limitedGateway struct {
	*harness
	clock *testClock
}

func newLimited(t *testing.T, teamLimits string, lm *limiter.Limiter, faults mock.Faults, clock *testClock, setup ...func(*Gateway)) *limitedGateway {
	t.Helper()
	price := `"price": {"input_per_million_usd": 100, "output_per_million_usd": 200}`
	return newLimitedModels(t, `[{"alias": "smart", "targets": [{"provider": "mock1", "model": "upstream-large", `+price+`}]}]`,
		teamLimits, lm, faults, clock, setup...)
}

// newLimitedModels builds the gateway and, before it serves anything, lets each setup function change it.
func newLimitedModels(t *testing.T, models, teamLimits string, lm *limiter.Limiter, faults mock.Faults, clock *testClock, setup ...func(*Gateway)) *limitedGateway {
	t.Helper()
	teams := fmt.Sprintf(`[
		{"name": "team-a", "limits": %s, "keys": [{"id": "a1", "sha256": %q}]},
		{"name": "team-b", "keys": [{"id": "b1", "sha256": %q}]}
	]`, teamLimits, HashKey(keyA), HashKey(keyB))
	return newLimitedTeams(t, models, teams, lm, faults, clock, setup...)
}

// limitedConfig is the configuration of these gateways: one provider, and the models and teams as given.
func limitedConfig(t *testing.T, models, teams string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(fmt.Sprintf(`{
		"providers": [{"name": "mock1", "base_url": "http://127.0.0.1:1"}],
		"models": %s,
		"teams": %s
	}`, models, teams)))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// newLimitedTeams is newLimitedModels with the teams written out, for a test that needs keys with limits of their own.
func newLimitedTeams(t *testing.T, models, teams string, lm *limiter.Limiter, faults mock.Faults, clock *testClock, setup ...func(*Gateway)) *limitedGateway {
	t.Helper()
	m := mock.New(mock.Options{Name: "mock1", Faults: faults})
	up := httptest.NewServer(m)
	t.Cleanup(up.Close)
	cfg := limitedConfig(t, models, teams)
	p := provider.NewOpenAI(provider.OpenAIOptions{Name: "mock1", BaseURL: up.URL + "/v1", RequestTimeout: 2 * time.Second, StreamIdleTimeout: 2 * time.Second})
	logs := &syncBuffer{}
	gw, err := New(cfg, map[string]chat.Provider{"mock1": p}, slog.New(slog.NewJSONHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if clock == nil {
		clock = &testClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	}
	if lm == nil {
		lm = limiter.New(limiter.Options{Now: clock.Now, Log: slog.New(slog.NewJSONHandler(logs, nil))})
	}
	gw.SetLimiter(lm)
	for _, f := range setup {
		f(gw)
	}
	srv := httptest.NewServer(gw)
	t.Cleanup(srv.Close)
	return &limitedGateway{harness: &harness{t: t, gw: srv, gateway: gw, mock: m, logs: logs}, clock: clock}
}

func askWith(extra string) string {
	return `{"model":"smart",` + extra + `"messages":[{"role":"user","content":"what is a gateway"}]}`
}

func header(t *testing.T, resp *http.Response, name string) int64 {
	t.Helper()
	v := resp.Header.Get(name)
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		t.Fatalf("header %s = %q, want a number; headers: %v", name, v, resp.Header)
	}
	return n
}

func usageOfAnswer(t *testing.T, body string) chat.Usage {
	t.Helper()
	var v struct {
		Usage chat.Usage `json:"usage"`
	}
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatal(err)
	}
	return v.Usage
}

func TestRequestsPerMinuteAreLimitedPerTeam(t *testing.T) {
	g := newLimited(t, `{"requests_per_minute": 3}`, nil, mock.Faults{}, nil)
	for i := range 3 {
		resp := g.chat(keyA, ask)
		if resp.StatusCode != 200 {
			t.Fatalf("request %d: %d %s", i+1, resp.StatusCode, readAll(t, resp.Body))
		}
		if header(t, resp, "X-RateLimit-Limit-Requests") != 3 || header(t, resp, "X-RateLimit-Remaining-Requests") != int64(2-i) {
			t.Fatalf("headers after request %d: %v", i+1, resp.Header)
		}
	}
	resp := g.chat(keyA, ask)
	e := errorOf(t, resp)
	if resp.StatusCode != 429 || e.Error.Code != "rate_limit_exceeded" || e.Error.Type != "rate_limit_error" {
		t.Fatalf("%d %+v", resp.StatusCode, e)
	}
	if resp.Header.Get("Retry-After") != "20" { // 3 a minute is one every 20 seconds
		t.Fatalf("Retry-After = %q, want 20", resp.Header.Get("Retry-After"))
	}
	if resp.Header.Get("X-Gateway-Provider") != "" {
		t.Fatal("a refused request must not reach a provider")
	}
	if served := g.mock.Stats().Served; served != 3 {
		t.Fatalf("the provider served %d requests, want 3", served)
	}

	// Another team is not affected by team-a's limit.
	for range 5 {
		if resp := g.chat(keyB, ask); resp.StatusCode != 200 || resp.Header.Get("X-RateLimit-Limit-Requests") != "" {
			t.Fatalf("team-b has no limits: %d %v", resp.StatusCode, resp.Header)
		}
	}

	g.clock.Advance(20 * time.Second)
	if resp := g.chat(keyA, ask); resp.StatusCode != 200 {
		t.Fatalf("after the wait: %d", resp.StatusCode)
	}
	if !strings.Contains(g.logs.String(), `"outcome":"rate_limited"`) {
		t.Fatalf("the refusal should be in the access log:\n%s", g.logs.String())
	}
}

func TestTokensAreReservedFromAnEstimateAndSettledToTheRealCount(t *testing.T) {
	// A request that sets no limit reserves the default answer length, 1024 tokens, so 2000 tokens a minute allows
	// one request in flight at a time. The estimate is given back when the answer is done, so that is no limit on how
	// many follow each other.
	g := newLimited(t, `{"tokens_per_minute": 2000}`, nil, mock.Faults{LatencyMs: 300}, nil)

	first := make(chan *http.Response, 1)
	go func() { first <- g.chat(keyA, ask) }()
	deadline := time.Now().Add(2 * time.Second)
	for g.mock.Stats().Requests == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	// The first request is in the provider, holding its reservation.
	resp := g.chat(keyA, ask)
	if resp.StatusCode != 429 || errorOf(t, resp).Error.Code != "rate_limit_exceeded" {
		t.Fatalf("a second request while the first holds 1000-odd tokens should wait: %d", resp.StatusCode)
	}
	if got := resp.Header.Get("X-RateLimit-Remaining-Tokens"); got == "" || header(t, resp, "X-RateLimit-Remaining-Tokens") > 1000 {
		t.Fatalf("remaining tokens while the first is in flight: %q", got)
	}

	r1 := <-first
	if r1.StatusCode != 200 {
		t.Fatalf("%d", r1.StatusCode)
	}
	used := usageOfAnswer(t, readAll(t, r1.Body))

	// Now it has settled: the real count replaces the estimate. Remaining as seen by the next request is the bucket
	// after the settlement, minus what that request reserves itself.
	resp = g.chat(keyA, ask)
	if resp.StatusCode != 200 {
		t.Fatalf("after the first one finished: %d", resp.StatusCode)
	}
	reserve := int64(1024) + int64(len(`[{"role":"user","content":"what is a gateway"}]`)+3)/4
	want := 2000 - int64(used.TotalTokens) - reserve
	if got := header(t, resp, "X-RateLimit-Remaining-Tokens"); got < want || got > want+2 { // a little refilled meanwhile
		t.Fatalf("remaining tokens = %d, want about %d (2000 - %d used - %d reserved)", got, want, used.TotalTokens, reserve)
	}
}

func TestAnAnswerLimitInTheRequestShrinksTheReservation(t *testing.T) {
	g := newLimited(t, `{"tokens_per_minute": 2000}`, nil, mock.Faults{}, nil)
	resp := g.chat(keyA, askWith(`"max_tokens": 100,`))
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	prompt := int64(len(`[{"role":"user","content":"what is a gateway"}]`)+3) / 4
	if got := header(t, resp, "X-RateLimit-Remaining-Tokens"); got != 2000-prompt-100 {
		t.Fatalf("remaining = %d, want %d", got, 2000-prompt-100)
	}
	// max_completion_tokens is the newer name for the same thing and wins when both are present.
	g2 := newLimited(t, `{"tokens_per_minute": 2000}`, nil, mock.Faults{}, nil)
	resp = g2.chat(keyA, askWith(`"max_tokens": 900, "max_completion_tokens": 50,`))
	if got := header(t, resp, "X-RateLimit-Remaining-Tokens"); got != 2000-prompt-50 {
		t.Fatalf("remaining = %d, want %d", got, 2000-prompt-50)
	}
}

func TestAFailedRequestGivesItsReservationBack(t *testing.T) {
	// 200 tokens a minute, and a request that reserves 162: after a failure that used nothing, an identical request
	// must still fit. If the reservation were kept, the second would be refused.
	g := newLimited(t, `{"tokens_per_minute": 200}`, nil, mock.Faults{ErrorRate: 1, ErrorStatus: 500}, nil)
	body := askWith(`"max_tokens": 150,`)
	if resp := g.chat(keyA, body); resp.StatusCode != 502 {
		t.Fatalf("the provider is down, want 502, got %d", resp.StatusCode)
	}
	g.mock.SetFaults(mock.Faults{})
	if resp := g.chat(keyA, body); resp.StatusCode != 200 {
		t.Fatalf("the failed request kept its reservation: %d", resp.StatusCode)
	}
}

func TestStreamedAnswersAreSettledFromTheUsageChunk(t *testing.T) {
	g := newLimited(t, `{"tokens_per_minute": 2000}`, nil, mock.Faults{}, nil)
	resp := g.chat(keyA, askWith(`"stream": true, "stream_options": {"include_usage": true},`))
	body := readAll(t, resp.Body)
	var used chat.Usage
	for _, line := range strings.Split(body, "\n") {
		if data, ok := strings.CutPrefix(line, "data: "); ok && strings.Contains(data, `"usage":{`) {
			var v struct {
				Usage chat.Usage `json:"usage"`
			}
			if err := json.Unmarshal([]byte(data), &v); err == nil {
				used = v.Usage
			}
		}
	}
	if used.TotalTokens == 0 {
		t.Fatalf("no usage in the stream:\n%s", body)
	}
	resp = g.chat(keyA, askWith(`"max_tokens": 10,`))
	prompt := int64(len(`[{"role":"user","content":"what is a gateway"}]`)+3) / 4
	want := 2000 - int64(used.TotalTokens) - prompt - 10
	if got := header(t, resp, "X-RateLimit-Remaining-Tokens"); got < want || got > want+2 {
		t.Fatalf("remaining = %d, want about %d", got, want)
	}
}

func TestAStreamThatNeverSentItsUsageIsChargedFromWhatWasDelivered(t *testing.T) {
	g := newLimited(t, `{"tokens_per_minute": 10000}`, nil, mock.Faults{CutStreamAfter: 2}, nil)
	resp := g.chat(keyA, askWith(`"stream": true,`))
	readAll(t, resp.Body)
	if !strings.Contains(g.logs.String(), `"outcome":"stream_error"`) {
		t.Fatalf("the stream should have broken:\n%s", g.logs.String())
	}
	g.mock.SetFaults(mock.Faults{})
	resp = g.chat(keyA, askWith(`"max_tokens": 10,`))
	prompt := int64(len(`[{"role":"user","content":"what is a gateway"}]`)+3) / 4
	got := header(t, resp, "X-RateLimit-Remaining-Tokens")
	fullRefund := 10000 - prompt - 10
	if got >= fullRefund {
		t.Fatalf("delivered output was not charged: remaining %d, a full refund would give %d", got, fullRefund)
	}
	if got <= 10000-1024-prompt-10 {
		t.Fatalf("the whole reservation stayed charged: remaining %d", got)
	}
}

func TestBudgetIsCountedFromPricesAndRunsOut(t *testing.T) {
	// $0.01 a day is 10000 millionths. With max_tokens 20 a request reserves its prompt at 100 and 20 answer tokens
	// at 200, so about 5200, and is charged what it really used.
	g := newLimited(t, `{"budget_usd": 0.01}`, nil, mock.Faults{}, nil)
	body := askWith(`"max_tokens": 20,`)
	prompt := int64(len(`[{"role":"user","content":"what is a gateway"}]`)+3) / 4
	reserve := prompt*100 + 20*200

	resp := g.chat(keyA, body)
	if resp.StatusCode != 200 {
		t.Fatalf("%d", resp.StatusCode)
	}
	if got := resp.Header.Get("X-Budget-Remaining-Usd"); got != fmt.Sprintf("%.6f", float64(10000-reserve)/1e6) {
		t.Fatalf("remaining budget %q, want %.6f", got, float64(10000-reserve)/1e6)
	}
	if resp.Header.Get("X-Budget-Resets") != "2026-01-02T00:00:00Z" {
		t.Fatalf("resets %q", resp.Header.Get("X-Budget-Resets"))
	}
	u := usageOfAnswer(t, readAll(t, resp.Body))
	spent := int64(u.PromptTokens)*100 + int64(u.CompletionTokens)*200
	if spent <= 0 || spent > reserve {
		t.Fatalf("spent %d against a reservation of %d", spent, reserve)
	}

	// Settled: the next request sees 10000 - spent - its own reservation.
	resp = g.chat(keyA, body)
	if got := resp.Header.Get("X-Budget-Remaining-Usd"); got != fmt.Sprintf("%.6f", float64(10000-spent-reserve)/1e6) {
		t.Fatalf("after settling: remaining %q, want %.6f", got, float64(10000-spent-reserve)/1e6)
	}

	// Keep going until the budget has no room for another reservation.
	var last *http.Response
	for range 10 {
		if last = g.chat(keyA, body); last.StatusCode != 200 {
			break
		}
	}
	e := errorOf(t, last)
	if last.StatusCode != 429 || e.Error.Code != "budget_exceeded" || e.Error.Type != "insufficient_quota" {
		t.Fatalf("%d %+v", last.StatusCode, e)
	}
	if last.Header.Get("X-Should-Retry") != "false" || last.Header.Get("Retry-After") != "" {
		t.Fatalf("a budget refusal must not invite a retry: %v", last.Header)
	}
	if !strings.Contains(e.Error.Message, "2026-01-02T00:00:00Z") {
		t.Fatalf("the message should say when the budget starts again: %s", e.Error.Message)
	}

	// The next day it starts again from zero.
	g.clock.Advance(24 * time.Hour)
	if resp := g.chat(keyA, body); resp.StatusCode != 200 {
		t.Fatalf("a new day: %d", resp.StatusCode)
	}
}

func TestAMonthlyBudgetSpansTheMonth(t *testing.T) {
	g := newLimited(t, `{"budget_usd": 0.01, "budget_period": "month"}`, nil, mock.Faults{}, nil)
	resp := g.chat(keyA, askWith(`"max_tokens": 20,`))
	if resp.Header.Get("X-Budget-Resets") != "2026-02-01T00:00:00Z" {
		t.Fatalf("resets %q", resp.Header.Get("X-Budget-Resets"))
	}
}

// brokenStore fails every call, like a Redis that is down.
type brokenStore struct{ calls atomic.Int64 }

func (b *brokenStore) Admit(context.Context, limiter.Admission) (limiter.Decision, error) {
	b.calls.Add(1)
	return limiter.Decision{}, errors.New("connection refused")
}
func (b *brokenStore) Settle(context.Context, limiter.Settlement) error {
	return errors.New("connection refused")
}

func TestWhenTheStoreIsDownThePolicyDecides(t *testing.T) {
	for _, tc := range []struct {
		policy limiter.Policy
		want   []int
	}{
		{limiter.PolicyLocal, []int{200, 200, 429, 429}}, // this process's own counter: 2 a minute
		{limiter.PolicyAllow, []int{200, 200, 200, 200}},
		{limiter.PolicyDeny, []int{503, 503, 503, 503}},
	} {
		t.Run(string(tc.policy), func(t *testing.T) {
			clock := &testClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
			lm := limiter.New(limiter.Options{Store: &brokenStore{}, Policy: tc.policy, Now: clock.Now})
			g := newLimited(t, `{"requests_per_minute": 2}`, lm, mock.Faults{}, clock)
			var got []int
			for range tc.want {
				resp := g.chat(keyA, ask)
				got = append(got, resp.StatusCode)
				if resp.StatusCode == 503 {
					if e := errorOf(t, resp); e.Error.Code != "rate_limiter_unavailable" || resp.Header.Get("Retry-After") == "" {
						t.Fatalf("%+v %v", e, resp.Header)
					}
				}
			}
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("statuses %v, want %v", got, tc.want)
			}
			// A team without limits never needs the store, so it is served whatever the policy.
			if resp := g.chat(keyB, ask); resp.StatusCode != 200 {
				t.Fatalf("a team without limits: %d", resp.StatusCode)
			}
		})
	}
}

func TestATeamWithoutLimitsNeverTouchesTheLimiter(t *testing.T) {
	store := &brokenStore{}
	lm := limiter.New(limiter.Options{Store: store, Policy: limiter.PolicyDeny})
	g := newLimited(t, `{"requests_per_minute": 2}`, lm, mock.Faults{}, nil)
	for range 5 {
		if resp := g.chat(keyB, ask); resp.StatusCode != 200 {
			t.Fatal(resp.StatusCode)
		}
	}
	if store.calls.Load() != 0 {
		t.Fatalf("the store was called %d times for a team without limits", store.calls.Load())
	}
}

func TestListingModelsDoesNotCountAgainstTheLimit(t *testing.T) {
	g := newLimited(t, `{"requests_per_minute": 1}`, nil, mock.Faults{}, nil)
	for range 5 {
		if resp := g.do(http.MethodGet, "/v1/models", keyA, ""); resp.StatusCode != 200 {
			t.Fatal(resp.StatusCode)
		}
	}
	if resp := g.chat(keyA, ask); resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
}

func TestARefusedRequestForAnUnknownModelDoesNotUseTheLimit(t *testing.T) {
	g := newLimited(t, `{"requests_per_minute": 1}`, nil, mock.Faults{}, nil)
	for range 3 {
		if resp := g.chat(keyA, `{"model":"nope","messages":[{"role":"user","content":"hi"}]}`); resp.StatusCode != 404 {
			t.Fatal(resp.StatusCode)
		}
	}
	if resp := g.chat(keyA, ask); resp.StatusCode != 200 {
		t.Fatalf("404s used up the team's request: %d", resp.StatusCode)
	}
}

func TestTheReservationAssumesTheMostExpensiveProviderInTheChain(t *testing.T) {
	// One target is cheap and the other, which a failover would use, costs ten times as much. Which one will answer is
	// not known when the request is admitted, so the budget holds back the worse case, in whichever order they are.
	small := `{"provider": "mock1", "model": "small", "price": {"input_per_million_usd": 10, "output_per_million_usd": 20}}`
	large := `{"provider": "mock1", "model": "large", "price": {"input_per_million_usd": 100, "output_per_million_usd": 200}}`
	for name, chain := range map[string]string{"cheap first": small + "," + large, "dear first": large + "," + small} {
		t.Run(name, func(t *testing.T) {
			g := newLimitedModels(t, `[{"alias": "smart", "targets": [`+chain+`]}]`, `{"budget_usd": 0.01}`, nil, mock.Faults{}, nil)
			prompt := int64(len(`[{"role":"user","content":"what is a gateway"}]`)+3) / 4
			resp := g.chat(keyA, askWith(`"max_tokens": 20,`))
			want := 10000 - (prompt*100 + 20*200)
			if got := resp.Header.Get("X-Budget-Remaining-Usd"); got != fmt.Sprintf("%.6f", float64(want)/1e6) {
				t.Fatalf("remaining %q, want %.6f", got, float64(want)/1e6)
			}
		})
	}
}

func TestTheAnsweringTargetsOwnPriceIsWhatIsCharged(t *testing.T) {
	// The cheap first target is down, so the dear second one answers, and its price is the one that applies.
	models := `[{"alias": "smart", "targets": [
		{"provider": "mock1", "model": "small", "price": {"input_per_million_usd": 10, "output_per_million_usd": 20}},
		{"provider": "mock1", "model": "large", "price": {"input_per_million_usd": 100, "output_per_million_usd": 200}}
	]}]`
	g := newLimitedModels(t, models, `{"budget_usd": 0.01}`, nil, mock.Faults{}, nil)
	body := askWith(`"max_tokens": 20,`)
	prompt := int64(len(`[{"role":"user","content":"what is a gateway"}]`)+3) / 4
	reserve := prompt*100 + 20*200
	resp := g.chat(keyA, body)
	u := usageOfAnswer(t, readAll(t, resp.Body))
	if resp.Header.Get("X-Gateway-Provider") != "mock1" {
		t.Fatal(resp.Header)
	}
	spent := int64(u.PromptTokens)*10 + int64(u.CompletionTokens)*20 // the first target answered: the small model's price
	resp = g.chat(keyA, body)
	want := 10000 - spent - reserve
	if got := resp.Header.Get("X-Budget-Remaining-Usd"); got != fmt.Sprintf("%.6f", float64(want)/1e6) {
		t.Fatalf("remaining %q, want %.6f (charged at the answering target's price)", got, float64(want)/1e6)
	}
}

func newBrokenLimiter(clock *testClock) *limiter.Limiter {
	return limiter.New(limiter.Options{Store: &brokenStore{}, Policy: limiter.PolicyLocal, Now: clock.Now})
}

func TestTheToolsOfARequestAreCountedInItsPromptEstimate(t *testing.T) {
	tools := `"tools":[{"type":"function","function":{"name":"lookup","description":"` + strings.Repeat("a long description of what the tool does. ", 90) + `","parameters":{"type":"object","properties":{}}}}],`
	messages := `[{"role":"user","content":"what is a gateway"}]`
	g := newLimited(t, `{"tokens_per_minute": 100000}`, nil, mock.Faults{}, nil)

	resp := g.chat(keyA, askWith(`"max_tokens": 100,`+tools))
	if resp.StatusCode != 200 {
		t.Fatalf("%d", resp.StatusCode)
	}
	toolBytes := len(strings.TrimSuffix(strings.SplitN(tools, `"tools":`, 2)[1], ","))
	want := int64(100000) - 100 - int64(len(messages)+toolBytes+3)/4
	if got := header(t, resp, "X-RateLimit-Remaining-Tokens"); got != want {
		t.Fatalf("remaining tokens = %d, want %d: the reservation should hold back the tools' tokens as well as the messages'", got, want)
	}
}
