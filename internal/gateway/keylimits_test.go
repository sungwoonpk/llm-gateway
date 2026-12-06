package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/limiter"
	"github.com/sungwoonpk/llm-gateway/internal/metrics"
	"github.com/sungwoonpk/llm-gateway/internal/mock"
)

// keyA2 is a second key of team-a, next to keyA (id a1). team-b has keyB and never has limits.
const keyA2 = "lgw-team-a-second-key"

// newKeyed is a gateway whose team-a has the given limits and two keys: a1, with the limits a1 gives, and a2, with
// those a2 gives. Each is written as JSON, and "null" means none.
func newKeyed(t *testing.T, teamLimits, a1, a2 string, lm *limiter.Limiter, clock *testClock, setup ...func(*Gateway)) *limitedGateway {
	t.Helper()
	price := `"price": {"input_per_million_usd": 100, "output_per_million_usd": 200}`
	models := `[{"alias": "smart", "targets": [{"provider": "mock1", "model": "upstream-large", ` + price + `}]}]`
	teams := fmt.Sprintf(`[
		{"name": "team-a", "limits": %s, "keys": [
			{"id": "a1", "sha256": %q, "limits": %s},
			{"id": "a2", "sha256": %q, "limits": %s}
		]},
		{"name": "team-b", "keys": [{"id": "b1", "sha256": %q}]}
	]`, teamLimits, HashKey(keyA), a1, HashKey(keyA2), a2, HashKey(keyB))
	return newLimitedTeams(t, models, teams, lm, mock.Faults{}, clock, setup...)
}

func TestAKeysOwnLimitAppliesToThatKeyOnly(t *testing.T) {
	g := newKeyed(t, `null`, `{"requests_per_minute": 2}`, `null`, nil, nil)
	for i := range 2 {
		resp := g.chat(keyA, ask)
		if resp.StatusCode != 200 {
			t.Fatalf("request %d: %d", i+1, resp.StatusCode)
		}
		if header(t, resp, "X-RateLimit-Limit-Requests") != 2 || header(t, resp, "X-RateLimit-Remaining-Requests") != int64(1-i) {
			t.Fatalf("headers after request %d: %v", i+1, resp.Header)
		}
	}
	resp := g.chat(keyA, ask)
	e := errorOf(t, resp)
	if resp.StatusCode != 429 || e.Error.Code != "rate_limit_exceeded" || resp.Header.Get("Retry-After") != "30" {
		t.Fatalf("%d %+v retry-after %q", resp.StatusCode, e, resp.Header.Get("Retry-After"))
	}
	if !strings.Contains(e.Error.Message, `key "a1" of team "team-a" is over its requests per minute limit`) {
		t.Fatalf("the message should name the key: %s", e.Error.Message)
	}
	if served := g.mock.Stats().Served; served != 2 {
		t.Fatalf("the provider served %d requests, want 2", served)
	}

	// The team has no limit, so the team's other key and another team go on.
	for range 5 {
		if resp := g.chat(keyA2, ask); resp.StatusCode != 200 || resp.Header.Get("X-RateLimit-Limit-Requests") != "" {
			t.Fatalf("a2 has no limits: %d %v", resp.StatusCode, resp.Header)
		}
		if resp := g.chat(keyB, ask); resp.StatusCode != 200 {
			t.Fatalf("team-b: %d", resp.StatusCode)
		}
	}

	g.clock.Advance(30 * time.Second)
	if resp := g.chat(keyA, ask); resp.StatusCode != 200 {
		t.Fatalf("after the wait: %d", resp.StatusCode)
	}
	if !strings.Contains(g.logs.String(), `"limited_by":"key"`) {
		t.Fatalf("the access log should say a key's limit refused:\n%s", g.logs.String())
	}
}

func TestAKeyWithoutLimitsInATeamWithoutLimitsNeverTouchesTheLimiter(t *testing.T) {
	store := &brokenStore{}
	lm := limiter.New(limiter.Options{Store: store, Policy: limiter.PolicyDeny})
	g := newKeyed(t, `null`, `{"requests_per_minute": 2}`, `null`, lm, nil)
	for range 5 {
		if resp := g.chat(keyA2, ask); resp.StatusCode != 200 {
			t.Fatal(resp.StatusCode)
		}
	}
	if store.calls.Load() != 0 {
		t.Fatalf("the store was called %d times for a key with no limits in a team with none", store.calls.Load())
	}
	if resp := g.chat(keyA, ask); resp.StatusCode != 503 {
		t.Fatalf("a1 has limits, so the broken store matters: %d", resp.StatusCode)
	}
}

func TestARequestTheKeyRefusesDoesNotUseUpTheTeam(t *testing.T) {
	// The team may send 10 a minute and a1 only 3. Refusing a1's fourth must leave the team with what it had.
	g := newKeyed(t, `{"requests_per_minute": 10}`, `{"requests_per_minute": 3}`, `null`, nil, nil)
	for range 3 {
		if resp := g.chat(keyA, ask); resp.StatusCode != 200 {
			t.Fatal(resp.StatusCode)
		}
	}
	if resp := g.chat(keyA, ask); resp.StatusCode != 429 {
		t.Fatalf("a1's fourth request should be refused: %d", resp.StatusCode)
	}
	resp := g.chat(keyA2, ask)
	if got := header(t, resp, "X-RateLimit-Remaining-Requests"); got != 6 { // 10 - 3 admitted for a1 - this one
		t.Fatalf("the team has %d left, want 6: the refused request used some", got)
	}
}

func TestARequestTheTeamRefusesGivesBackWhatTheKeyHadReserved(t *testing.T) {
	// The key is asked first and says yes; the team then says no. The key's request and tokens must go back, or a key
	// would lose capacity to requests that never ran.
	clock := &testClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	lm := limiter.New(limiter.Options{Now: clock.Now})
	keyLimits := limiter.Limits{RequestsPerMinute: 5, TokensPerMinute: 100000}
	g := newKeyed(t, `{"requests_per_minute": 2}`, `{"requests_per_minute": 5, "tokens_per_minute": 100000}`, `null`, lm, clock)
	for range 2 {
		if resp := g.chat(keyA2, ask); resp.StatusCode != 200 { // a2 has no limit of its own and uses up the team's
			t.Fatal(resp.StatusCode)
		}
	}
	resp := g.chat(keyA, ask)
	e := errorOf(t, resp)
	if resp.StatusCode != 429 || !strings.Contains(e.Error.Message, `team "team-a" is over its requests per minute limit`) {
		t.Fatalf("%d %+v", resp.StatusCode, e)
	}
	if strings.Contains(e.Error.Message, "key") {
		t.Fatalf("the team refused, so the message should name the team: %s", e.Error.Message)
	}
	if !strings.Contains(g.logs.String(), `"limited_by":"team"`) {
		t.Fatalf("the access log should say the team's limit refused:\n%s", g.logs.String())
	}
	_, d, err := lm.Admit(context.Background(), keySubject("team-a", "a1"), keyLimits, 1, 0)
	if err != nil || !d.Allowed {
		t.Fatal(d, err)
	}
	if d.RemainingRequests != 4 || d.RemainingTokens != 99999 {
		t.Fatalf("the key's bucket should be as full as before the refused request (4 requests and 99999 tokens left after this probe): %+v", d)
	}
}

func TestAKeysBudgetRunsOutWithoutTheTeamsOrTheOtherKeys(t *testing.T) {
	g := newKeyed(t, `null`, `{"budget_usd": 0.01}`, `null`, nil, nil)
	body := askWith(`"max_tokens": 20,`)
	prompt := int64(len(`[{"role":"user","content":"what is a gateway"}]`)+3) / 4
	var last *http.Response
	for i := range 10 {
		last = g.chat(keyA, body)
		if i == 0 {
			// Only the key has a budget, and it is still priced and reserved: the worst case is held back up front.
			if got, want := last.Header.Get("X-Budget-Remaining-Usd"), fmt.Sprintf("%.6f", float64(10000-(prompt*100+20*200))/1e6); got != want {
				t.Fatalf("the first request left %q of the key's budget, want %s", got, want)
			}
		}
		if last.StatusCode != 200 {
			break
		}
	}
	e := errorOf(t, last)
	if last.StatusCode != 429 || e.Error.Code != "budget_exceeded" || last.Header.Get("X-Should-Retry") != "false" {
		t.Fatalf("%d %+v %v", last.StatusCode, e, last.Header)
	}
	if !strings.Contains(e.Error.Message, `for key "a1" of team "team-a" has no room`) || !strings.Contains(e.Error.Message, "2026-01-02T00:00:00Z") {
		t.Fatalf("the message should name the key and say when it starts again: %s", e.Error.Message)
	}
	if resp := g.chat(keyA2, body); resp.StatusCode != 200 {
		t.Fatalf("another key of the team is not held to a1's budget: %d", resp.StatusCode)
	}
	g.clock.Advance(24 * time.Hour)
	if resp := g.chat(keyA, body); resp.StatusCode != 200 {
		t.Fatalf("a new day: %d", resp.StatusCode)
	}
}

func TestTheClientIsToldAboutWhicheverLimitIsTighter(t *testing.T) {
	// Requests: the team is tighter (3 against 10). Tokens: the key is (2000 against 5000). Budget: the key (a cent
	// against two). Each header comes from the scope with the least left of that kind.
	g := newKeyed(t,
		`{"requests_per_minute": 3, "tokens_per_minute": 5000, "budget_usd": 0.02}`,
		`{"requests_per_minute": 10, "tokens_per_minute": 2000, "budget_usd": 0.01}`, `null`, nil, nil)
	prompt := int64(len(`[{"role":"user","content":"what is a gateway"}]`)+3) / 4
	resp := g.chat(keyA, askWith(`"max_tokens": 20,`))
	if resp.StatusCode != 200 {
		t.Fatal(resp.StatusCode)
	}
	if header(t, resp, "X-RateLimit-Limit-Requests") != 3 || header(t, resp, "X-RateLimit-Remaining-Requests") != 2 {
		t.Fatalf("requests should come from the team: %v", resp.Header)
	}
	if header(t, resp, "X-RateLimit-Limit-Tokens") != 2000 || header(t, resp, "X-RateLimit-Remaining-Tokens") != 2000-prompt-20 {
		t.Fatalf("tokens should come from the key: %v", resp.Header)
	}
	if got, want := resp.Header.Get("X-Budget-Remaining-Usd"), fmt.Sprintf("%.6f", float64(10000-(prompt*100+20*200))/1e6); got != want {
		t.Fatalf("the budget should come from the key: %q, want %s", got, want)
	}
	if resp.Header.Get("X-Budget-Resets") != "2026-01-02T00:00:00Z" {
		t.Fatalf("resets %q", resp.Header.Get("X-Budget-Resets"))
	}

	// A key that has less limit than the team's left in one respect says nothing about the kinds it does not limit.
	g2 := newKeyed(t, `{"tokens_per_minute": 5000}`, `{"requests_per_minute": 10}`, `null`, nil, nil)
	resp = g2.chat(keyA, askWith(`"max_tokens": 20,`))
	if header(t, resp, "X-RateLimit-Limit-Requests") != 10 || header(t, resp, "X-RateLimit-Limit-Tokens") != 5000 || resp.Header.Get("X-Budget-Remaining-Usd") != "" {
		t.Fatalf("%v", resp.Header)
	}
}

func TestWhenTheTwoLimitsAreEqualTheKeyIsReported(t *testing.T) {
	g := newKeyed(t, `{"requests_per_minute": 5}`, `{"requests_per_minute": 5}`, `null`, nil, nil)
	resp := g.chat(keyA, ask)
	// Both have 4 left: either answer is true, and the report must not flip between them.
	if header(t, resp, "X-RateLimit-Limit-Requests") != 5 || header(t, resp, "X-RateLimit-Remaining-Requests") != 4 {
		t.Fatalf("%v", resp.Header)
	}
}

func TestSettlingTellsBothTheKeyAndTheTeam(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	lm := limiter.New(limiter.Options{Now: clock.Now})
	teamLimits := limiter.Limits{TokensPerMinute: 5000}
	keyLimits := limiter.Limits{TokensPerMinute: 2000}
	g := newKeyed(t, `{"tokens_per_minute": 5000}`, `{"tokens_per_minute": 2000}`, `null`, lm, clock)
	prompt := int64(len(`[{"role":"user","content":"what is a gateway"}]`)+3) / 4
	resp := g.chat(keyA, askWith(`"max_tokens": 200,`))
	used := int64(usageOfAnswer(t, readAll(t, resp.Body)).TotalTokens)
	if used <= 0 || used >= prompt+200 {
		t.Fatalf("this test needs an answer that used less than was reserved: used %d, reserved %d", used, prompt+200)
	}
	// Settled: the reservation is replaced by what was used, in both counters.
	_, d, _ := lm.Admit(context.Background(), keySubject("team-a", "a1"), keyLimits, 0, 0)
	if d.RemainingTokens != 2000-used {
		t.Fatalf("the key has %d tokens left, want %d", d.RemainingTokens, 2000-used)
	}
	_, d, _ = lm.Admit(context.Background(), teamSubject("team-a"), teamLimits, 0, 0)
	if d.RemainingTokens != 5000-used {
		t.Fatalf("the team has %d tokens left, want %d", d.RemainingTokens, 5000-used)
	}
}

func TestAFailedRequestGivesBackBothReservations(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	lm := limiter.New(limiter.Options{Now: clock.Now})
	keyLimits := limiter.Limits{TokensPerMinute: 2000}
	g := newKeyed(t, `{"tokens_per_minute": 5000}`, `{"tokens_per_minute": 2000}`, `null`, lm, clock)
	g.mock.SetFaults(mock.Faults{ErrorRate: 1, ErrorStatus: 500})
	if resp := g.chat(keyA, askWith(`"max_tokens": 150,`)); resp.StatusCode != 502 {
		t.Fatalf("the provider is down: %d", resp.StatusCode)
	}
	_, d, _ := lm.Admit(context.Background(), keySubject("team-a", "a1"), keyLimits, 0, 0)
	if d.RemainingTokens != 2000 {
		t.Fatalf("the key kept a reservation for a request that used nothing: %d left", d.RemainingTokens)
	}
}

func TestKeyAndTeamCountersCanNeverBeTheSame(t *testing.T) {
	// Team names and key ids are free text, so a clumsy scheme could let a team called "a/b" share counters with key
	// "b" of team "a". Every pair below must differ.
	subjects := map[string]string{
		"team a/b":        teamSubject("a/b"),
		"team a":          teamSubject("a"),
		"key b of a":      keySubject("a", "b"),
		"key c of a/b":    keySubject("a/b", "c"),
		"key b/c of a":    keySubject("a", "b/c"),
		"team k/1/a/b":    teamSubject("k/1/a/b"),
		"team t/a":        teamSubject("t/a"),
		"key b of t":      keySubject("t", "b"),
		"key b of a, 2nd": keySubject("a", "b2"),
	}
	seen := map[string]string{}
	for name, s := range subjects {
		if other, dup := seen[s]; dup {
			t.Fatalf("%s and %s are both counted under %q", name, other, s)
		}
		seen[s] = name
	}
}

func scrape(t *testing.T, m *metrics.Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	b, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestRefusalsAreCountedUnderTheKeyOrUnderTheTeam(t *testing.T) {
	m := metrics.New()
	g := newKeyed(t, `{"requests_per_minute": 3}`, `{"requests_per_minute": 1}`, `null`, nil, nil, func(g *Gateway) { g.SetTelemetry(m, nil) })
	g.chat(keyA, ask)  // the team's first
	g.chat(keyA, ask)  // refused by the key's limit of one a minute, and so not counted against the team
	g.chat(keyA2, ask) // the team's second
	g.chat(keyA2, ask) // the team's third
	g.chat(keyA2, ask) // refused by the team's limit of three a minute
	page := scrape(t, m)
	for _, want := range []string{
		`llm_gateway_limited_total{key="a1",reason="requests",team="team-a"} 1`,
		`llm_gateway_limited_total{key="",reason="requests",team="team-a"} 1`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("missing %s in:\n%s", want, page)
		}
	}
}

// pickyStore is a store that cannot be reached for one subject only, as if one Redis shard were down.
type pickyStore struct {
	inner    limiter.Store
	failFor  string
	failures int
}

func (p *pickyStore) Admit(ctx context.Context, a limiter.Admission) (limiter.Decision, error) {
	if a.Team == p.failFor {
		p.failures++
		return limiter.Decision{}, errors.New("connection refused")
	}
	return p.inner.Admit(ctx, a)
}

func (p *pickyStore) Settle(ctx context.Context, s limiter.Settlement) error {
	return p.inner.Settle(ctx, s)
}

func TestWhenTheTeamsCounterCannotBeReachedTheKeysReservationIsGivenBack(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	inner := limiter.NewMemory(limiter.WithMemoryClock(clock.Now))
	store := &pickyStore{inner: inner, failFor: teamSubject("team-a")}
	lm := limiter.New(limiter.Options{Store: store, Policy: limiter.PolicyDeny, Now: clock.Now})
	keyLimits := limiter.Limits{RequestsPerMinute: 5}
	g := newKeyed(t, `{"requests_per_minute": 100}`, `{"requests_per_minute": 5}`, `null`, lm, clock)
	resp := g.chat(keyA, ask)
	if e := errorOf(t, resp); resp.StatusCode != 503 || e.Error.Code != "rate_limiter_unavailable" {
		t.Fatalf("%d %+v", resp.StatusCode, e)
	}
	if store.failures != 1 {
		t.Fatalf("the team's counter was asked %d times, want once", store.failures)
	}
	d, err := inner.Admit(context.Background(), limiter.Admission{Team: keySubject("team-a", "a1"), Limits: keyLimits})
	if err != nil || !d.Allowed || d.RemainingRequests != 4 {
		t.Fatalf("the key should still have its whole bucket (4 left after this probe): %+v %v", d, err)
	}
}
