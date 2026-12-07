package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/limiter"
	"github.com/sungwoonpk/llm-gateway/internal/mock"
	"github.com/sungwoonpk/llm-gateway/internal/usage"
)

// counts is the usage object of a report as a client reads it.
type counts struct {
	Requests         int64   `json:"requests"`
	OK               int64   `json:"ok"`
	Refused          int64   `json:"refused"`
	Failed           int64   `json:"failed"`
	PromptTokens     int64   `json:"prompt_tokens"`
	CompletionTokens int64   `json:"completion_tokens"`
	CostUSD          float64 `json:"cost_usd"`
}

type keyReport struct {
	Object     string `json:"object"`
	Team       string `json:"team"`
	Key        string `json:"key"`
	From       string `json:"from"`
	To         string `json:"to"`
	Totals     counts `json:"totals"`
	TeamTotals counts `json:"team_totals"`
	Days       []struct {
		Date string `json:"date"`
		Key  counts `json:"key"`
		Team counts `json:"team"`
	} `json:"days"`
	Models []struct {
		Model string `json:"model"`
		Key   counts `json:"key"`
		Team  counts `json:"team"`
	} `json:"models"`
	Limits map[string]json.RawMessage `json:"limits"`
}

type operatorReport struct {
	Object string `json:"object"`
	From   string `json:"from"`
	To     string `json:"to"`
	Totals counts `json:"totals"`
	Teams  []struct {
		Team   string `json:"team"`
		Totals counts `json:"totals"`
		Keys   []struct {
			Key        string `json:"key"`
			Configured bool   `json:"configured"`
			Totals     counts `json:"totals"`
		} `json:"keys"`
	} `json:"teams"`
	Days []struct {
		Date  string `json:"date"`
		Team  string `json:"team"`
		Key   string `json:"key"`
		Usage counts `json:"usage"`
	} `json:"days"`
	Models []struct {
		Team  string `json:"team"`
		Key   string `json:"key"`
		Model string `json:"model"`
		Usage counts `json:"usage"`
	} `json:"models"`
}

// usageWithClock gives the gateway a ledger and a notion of today that follow the test's clock.
func usageWithClock(clock *testClock) func(*Gateway) {
	return func(g *Gateway) {
		g.now = clock.Now
		g.SetUsage(usage.New(usage.NewMemory(clock.Now), usage.Options{Now: clock.Now}))
	}
}

func newMetered(t *testing.T, teamLimits, a1, a2 string) *limitedGateway {
	t.Helper()
	clock := &testClock{t: time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)}
	return newKeyed(t, teamLimits, a1, a2, nil, clock, usageWithClock(clock))
}

func (g *limitedGateway) report(key, query string) (*http.Response, keyReport) {
	g.t.Helper()
	resp := g.do(http.MethodGet, "/v1/usage"+query, key, "")
	var r keyReport
	if resp.StatusCode == 200 {
		if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
			g.t.Fatal(err)
		}
	}
	return resp, r
}

func (g *limitedGateway) operator(query string) (*http.Response, operatorReport) {
	g.t.Helper()
	rec := httptest.NewRecorder()
	g.gateway.OperatorUsage().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage"+query, nil))
	resp := rec.Result()
	var r operatorReport
	if resp.StatusCode == 200 {
		if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
			g.t.Fatal(err)
		}
	}
	return resp, r
}

func TestAKeySeesItsOwnUsageAndItsTeamsTotal(t *testing.T) {
	g := newMetered(t, `null`, `{"requests_per_minute": 2}`, `null`)
	var prompt, completion int64
	for range 2 {
		resp := g.chat(keyA, askWith(`"max_tokens": 20,`))
		u := usageOfAnswer(t, readAll(t, resp.Body))
		prompt, completion = prompt+int64(u.PromptTokens), completion+int64(u.CompletionTokens)
	}
	if resp := g.chat(keyA, ask); resp.StatusCode != 429 { // the key's third in a minute
		t.Fatal(resp.StatusCode)
	}
	resp := g.chat(keyA2, askWith(`"max_tokens": 20,`))
	u2 := usageOfAnswer(t, readAll(t, resp.Body))
	g.chat(keyB, ask) // another team altogether

	resp, r := g.report(keyA, "")
	if resp.StatusCode != 200 || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("%d %v", resp.StatusCode, resp.Header)
	}
	if r.Object != "usage" || r.Team != "team-a" || r.Key != "a1" || r.From != "2026-01-01" || r.To != "2026-01-01" {
		t.Fatalf("%+v", r)
	}
	wantCost := float64(prompt*100+completion*200) / 1e6
	k := r.Totals
	if k.Requests != 3 || k.OK != 2 || k.Refused != 1 || k.Failed != 0 || k.PromptTokens != prompt || k.CompletionTokens != completion || k.CostUSD != wantCost {
		t.Fatalf("a1's totals %+v, want 3 requests, 2 ok, 1 refused, %d+%d tokens, $%v", k, prompt, completion, wantCost)
	}
	tm := r.TeamTotals
	if tm.Requests != 4 || tm.OK != 3 || tm.Refused != 1 || tm.PromptTokens != prompt+int64(u2.PromptTokens) {
		t.Fatalf("the team's totals %+v: a2's request should be in, team-b's not", tm)
	}
	if len(r.Days) != 1 || r.Days[0].Date != "2026-01-01" || r.Days[0].Key != k || r.Days[0].Team != tm {
		t.Fatalf("%+v", r.Days)
	}

	// The other key sees its own numbers and the same team total.
	_, r2 := g.report(keyA2, "")
	if r2.Key != "a2" || r2.Totals.Requests != 1 || r2.TeamTotals != tm {
		t.Fatalf("%+v", r2)
	}
}

func TestEveryWayARequestCanEndIsCountedForTheKey(t *testing.T) {
	g := newMetered(t, `null`, `null`, `null`)
	g.chat(keyA, ask)                                                            // ok
	g.chat(keyA, `{"model":"nope","messages":[{"role":"user","content":"hi"}]}`) // the client's mistake
	g.chat(keyA, `not json`)                                                     // the client's mistake
	g.mock.SetFaults(mock.Faults{ErrorRate: 1, ErrorStatus: 500})
	g.chat(keyA, ask) // the provider fails: ours
	g.chat("a-key-nobody-knows", ask)

	_, r := g.report(keyA, "")
	want := counts{Requests: 4, OK: 1, Failed: 1}
	got := r.Totals
	got.PromptTokens, got.CompletionTokens, got.CostUSD = 0, 0, 0
	if got != want {
		t.Fatalf("totals %+v, want %+v: bad requests and unknown models count as requests and as nothing else", got, want)
	}
	if r.TeamTotals.Requests != 4 {
		t.Fatalf("a request with an unknown key belongs to no team: %+v", r.TeamTotals)
	}
	rows, err := g.gateway.usage.Report(context.Background(), usage.Query{Teams: []string{""}, From: g.clock.Now(), To: g.clock.Now()})
	if err != nil || len(rows) != 0 {
		t.Fatalf("a request that did not say who it is was written to the ledger: %+v %v", rows, err)
	}
}

func TestABudgetRefusalIsRefusedAndAnUnreachableLimitStoreIsFailed(t *testing.T) {
	g := newMetered(t, `null`, `{"budget_usd": 0.01}`, `null`)
	var refused int64
	for range 10 {
		if resp := g.chat(keyA, askWith(`"max_tokens": 20,`)); resp.StatusCode == 429 {
			refused++
			break
		}
	}
	if _, r := g.report(keyA, ""); refused != 1 || r.Totals.Refused != 1 || r.Totals.Failed != 0 {
		t.Fatalf("a budget refusal is a refusal: %+v", r.Totals)
	}

	clock := &testClock{t: time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)}
	lm := limiter.New(limiter.Options{Store: &brokenStore{}, Policy: limiter.PolicyDeny, Now: clock.Now})
	g2 := newKeyed(t, `null`, `{"requests_per_minute": 5}`, `null`, lm, clock, usageWithClock(clock))
	if resp := g2.chat(keyA, ask); resp.StatusCode != 503 {
		t.Fatal(resp.StatusCode)
	}
	if _, r := g2.report(keyA2, ""); r.TeamTotals.Failed != 1 || r.TeamTotals.Refused != 0 {
		t.Fatalf("a limit store that is down is the gateway's failure, not the client's: %+v", r.TeamTotals)
	}
}

func TestAStreamIsCountedFromItsUsageAndABrokenOneIsFailed(t *testing.T) {
	g := newMetered(t, `null`, `null`, `null`)
	resp := g.chat(keyA, askWith(`"stream": true, "stream_options": {"include_usage": true},`))
	body := readAll(t, resp.Body)
	var used struct{ prompt, completion int64 }
	for _, line := range strings.Split(body, "\n") {
		if data, ok := strings.CutPrefix(line, "data: "); ok && strings.Contains(data, `"usage":{`) {
			var v struct {
				Usage struct {
					P int64 `json:"prompt_tokens"`
					C int64 `json:"completion_tokens"`
				} `json:"usage"`
			}
			if json.Unmarshal([]byte(data), &v) == nil {
				used.prompt, used.completion = v.Usage.P, v.Usage.C
			}
		}
	}
	if used.completion == 0 {
		t.Fatalf("no usage in the stream:\n%s", body)
	}
	_, r := g.report(keyA, "")
	if r.Totals.OK != 1 || r.Totals.PromptTokens != used.prompt || r.Totals.CompletionTokens != used.completion || r.Totals.CostUSD == 0 {
		t.Fatalf("%+v, want the stream's own usage %+v", r.Totals, used)
	}

	g.mock.SetFaults(mock.Faults{CutStreamAfter: 2})
	readAll(t, g.chat(keyA, askWith(`"stream": true,`)).Body)
	_, r = g.report(keyA, "")
	if r.Totals.Requests != 2 || r.Totals.Failed != 1 || r.Totals.PromptTokens != used.prompt {
		t.Fatalf("a stream cut short is a failed request with no tokens: %+v", r.Totals)
	}
}

func TestAskingForUsageNeedsAKeyAndCostsNothing(t *testing.T) {
	g := newMetered(t, `null`, `{"requests_per_minute": 2}`, `null`)
	if resp := g.do(http.MethodGet, "/v1/usage", "", ""); resp.StatusCode != 401 || resp.Header.Get("WWW-Authenticate") == "" {
		t.Fatalf("%d", resp.StatusCode)
	}
	if resp := g.do(http.MethodGet, "/v1/usage", "nope", ""); resp.StatusCode != 401 {
		t.Fatalf("%d", resp.StatusCode)
	}
	for range 6 {
		if resp, _ := g.report(keyA, ""); resp.StatusCode != 200 {
			t.Fatal(resp.StatusCode)
		}
	}
	// None of that used up a1's two requests a minute, and none of it shows up as usage.
	for range 2 {
		if resp := g.chat(keyA, ask); resp.StatusCode != 200 {
			t.Fatalf("asking for usage used up a request: %d", resp.StatusCode)
		}
	}
	if _, r := g.report(keyA, ""); r.Totals.Requests != 2 {
		t.Fatalf("the reports counted themselves: %+v", r.Totals)
	}
}

func TestAReportsFieldsComeInTheOrderAPersonReadsThem(t *testing.T) {
	g := newMetered(t, `null`, `null`, `null`)
	g.chat(keyA, ask)
	body := readAll(t, g.do(http.MethodGet, "/v1/usage", keyA, "").Body)
	assertOrder(t, body, `"object"`, `"team"`, `"key"`, `"from"`, `"to"`, `"totals"`, `"team_totals"`, `"days"`, `"models"`, `"limits"`)
	rec := httptest.NewRecorder()
	g.gateway.OperatorUsage().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage", nil))
	assertOrder(t, rec.Body.String(), `"object"`, `"from"`, `"to"`, `"totals"`, `"teams"`, `"days"`, `"models"`)
}

func assertOrder(t *testing.T, body string, fields ...string) {
	t.Helper()
	at := -1
	for _, f := range fields {
		i := strings.Index(body, f)
		if i < 0 || i < at {
			t.Fatalf("%s should come after the field before it in:\n%s", f, body)
		}
		at = i
	}
}

func TestAReportCanBeAskedForARangeOfDays(t *testing.T) {
	g := newMetered(t, `null`, `null`, `null`)
	g.chat(keyA, ask)
	g.chat(keyA, ask)
	g.clock.Advance(24 * time.Hour)
	g.chat(keyA, ask)

	// Without parameters: the month so far.
	_, r := g.report(keyA, "")
	if r.From != "2026-01-01" || r.To != "2026-01-02" || r.Totals.Requests != 3 || len(r.Days) != 2 {
		t.Fatalf("%+v", r)
	}
	if r.Days[0].Date != "2026-01-01" || r.Days[0].Key.Requests != 2 || r.Days[1].Date != "2026-01-02" || r.Days[1].Key.Requests != 1 {
		t.Fatalf("days come oldest first: %+v", r.Days)
	}
	_, r = g.report(keyA, "?from=2026-01-02")
	if r.From != "2026-01-02" || r.Totals.Requests != 1 || len(r.Days) != 1 {
		t.Fatalf("%+v", r)
	}
	_, r = g.report(keyA, "?from=2026-01-01&to=2026-01-01")
	if r.Totals.Requests != 2 {
		t.Fatalf("%+v", r)
	}
	_, r = g.report(keyA, "?from=2025-12-20&to=2025-12-31")
	if r.Totals.Requests != 0 || r.Days == nil || len(r.Days) != 0 {
		t.Fatalf("a range with nothing in it is an empty list, not null: %+v", r)
	}
}

func TestABadRangeIsRefusedWithAReason(t *testing.T) {
	g := newMetered(t, `null`, `null`, `null`)
	for name, tc := range map[string]struct{ query, want string }{
		"not a date":         {"?from=yesterday", `from must be a day such as 2026-12-01`},
		"not a date to":      {"?to=2026-13-40", `to must be a day`},
		"backwards":          {"?from=2026-01-02&to=2026-01-01", "to must not be before from"},
		"a future start":     {"?from=2026-02-01", "to must not be before from"},
		"too long for a key": {"?from=2025-11-01&to=2026-01-01", "at most 31 days"},
		"older than kept":    {"?from=2025-09-01&to=2025-09-10", "usage is kept for the last 62 days"},
	} {
		t.Run(name, func(t *testing.T) {
			resp, _ := g.report(keyA, tc.query)
			if resp.StatusCode != 400 {
				t.Fatalf("%d", resp.StatusCode)
			}
			if e := errorOf(t, resp); e.Error.Code != "invalid_request_error" || !strings.Contains(e.Error.Message, tc.want) {
				t.Fatalf("%+v, want %q", e, tc.want)
			}
		})
	}
	// Exactly 31 days is fine.
	if resp, _ := g.report(keyA, "?from=2025-12-02&to=2026-01-01"); resp.StatusCode != 200 {
		t.Fatalf("31 days: %d", resp.StatusCode)
	}
}

func TestAReportEchoesTheConfiguredLimits(t *testing.T) {
	g := newMetered(t, `{"requests_per_minute": 10}`, `{"tokens_per_minute": 500}`, `null`)
	_, r := g.report(keyA, "")
	if string(r.Limits["team"]) != `{"requests_per_minute":10,"tokens_per_minute":0,"budget_usd":0,"budget_period":""}` ||
		string(r.Limits["key"]) != `{"requests_per_minute":0,"tokens_per_minute":500,"budget_usd":0,"budget_period":""}` {
		t.Fatalf("%s", r.Limits)
	}
	_, r = g.report(keyA2, "")
	if string(r.Limits["key"]) != "null" {
		t.Fatalf("a key without limits has none: %s", r.Limits["key"])
	}
}

func TestTheOperatorSeesEveryTeamAndKey(t *testing.T) {
	g := newMetered(t, `null`, `null`, `null`)
	g.chat(keyA, ask)
	g.chat(keyA, ask)
	g.chat(keyA2, ask)
	g.chat(keyB, ask)
	g.clock.Advance(24 * time.Hour)
	g.chat(keyA, ask)
	// A key that has since been taken out of the configuration.
	g.gateway.usage.Record(usage.Entry{Team: "team-a", Key: "old-key", At: g.clock.Now(), Counts: usage.Counts{Requests: 7, OK: 7}})

	resp, r := g.operator("")
	if resp.StatusCode != 200 || r.Object != "usage_report" || r.From != "2026-01-01" || r.To != "2026-01-02" {
		t.Fatalf("%d %+v", resp.StatusCode, r)
	}
	if r.Totals.Requests != 12 || len(r.Teams) != 2 || r.Teams[0].Team != "team-a" || r.Teams[1].Team != "team-b" {
		t.Fatalf("%+v", r)
	}
	a := r.Teams[0]
	if a.Totals.Requests != 11 || len(a.Keys) != 3 {
		t.Fatalf("%+v", a)
	}
	keys := map[string]int64{}
	for _, k := range a.Keys {
		keys[k.Key] = k.Totals.Requests
		if k.Configured != (k.Key != "old-key") {
			t.Fatalf("key %s configured = %v", k.Key, k.Configured)
		}
	}
	if keys["a1"] != 3 || keys["a2"] != 1 || keys["old-key"] != 7 {
		t.Fatalf("%+v", keys)
	}
	if r.Teams[1].Totals.Requests != 1 || len(r.Teams[1].Keys) != 1 || r.Teams[1].Keys[0].Key != "b1" {
		t.Fatalf("%+v", r.Teams[1])
	}
	if len(r.Days) != 5 || r.Days[0].Date != "2026-01-01" || r.Days[4].Date != "2026-01-02" || r.Days[4].Key != "old-key" {
		t.Fatalf("daily rows, oldest first, then team, then key: %+v", r.Days)
	}
}

func TestTheOperatorListsConfiguredKeysThatHaveUsedNothing(t *testing.T) {
	g := newMetered(t, `null`, `null`, `null`)
	_, r := g.operator("")
	if r.Totals.Requests != 0 || len(r.Teams) != 2 || len(r.Teams[0].Keys) != 2 || r.Days == nil || len(r.Days) != 0 {
		t.Fatalf("an idle gateway still lists its teams and keys, with zeros: %+v", r)
	}
}

func TestTheOperatorCanAskForOneTeamAndALongerRange(t *testing.T) {
	g := newMetered(t, `null`, `null`, `null`)
	g.chat(keyA, ask)
	g.chat(keyB, ask)
	_, r := g.operator("?team=team-b")
	if len(r.Teams) != 1 || r.Teams[0].Team != "team-b" || r.Totals.Requests != 1 {
		t.Fatalf("%+v", r)
	}
	resp, _ := g.operator("?team=nobody")
	if e := errorOf(t, resp); resp.StatusCode != 404 || e.Error.Code != "team_not_found" || e.Error.Type != "invalid_request_error" {
		t.Fatalf("%d %+v", resp.StatusCode, e)
	}
	// 62 days is the whole retention, which a key may not ask for in one call but the operator may.
	if resp, _ := g.operator("?from=2025-11-01&to=2026-01-01"); resp.StatusCode != 200 {
		t.Fatalf("the operator may read the whole retention: %d", resp.StatusCode)
	}
	if resp, _ := g.operator("?from=2025-10-01&to=2026-01-01"); resp.StatusCode != 400 {
		t.Fatalf("more than the retention: %d", resp.StatusCode)
	}
	if resp, _ := g.operator("?from=bad"); resp.StatusCode != 400 {
		t.Fatalf("%d", resp.StatusCode)
	}
}

// deadStore cannot be reached.
type deadStore struct{ adds int }

func (d *deadStore) Add(context.Context, usage.Slot, usage.Counts) error {
	d.adds++
	return errors.New("connection refused")
}
func (d *deadStore) Read(context.Context, []string, string, string) ([]usage.Row, error) {
	return nil, errors.New("connection refused")
}

func TestWhenTheLedgerIsDownRequestsAreStillServedAndReportsSayWhy(t *testing.T) {
	clock := &testClock{t: time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)}
	store := &deadStore{}
	g := newKeyed(t, `null`, `null`, `null`, nil, clock, func(g *Gateway) {
		g.now = clock.Now
		g.SetUsage(usage.New(store, usage.Options{FlushEvery: time.Hour, Now: clock.Now}))
	})
	for range 3 {
		if resp := g.chat(keyA, ask); resp.StatusCode != 200 {
			t.Fatalf("a request must not depend on the ledger: %d", resp.StatusCode)
		}
	}
	if store.adds != 0 {
		t.Fatalf("a request should not wait for the store, but it was written %d times", store.adds)
	}
	resp, _ := g.report(keyA, "")
	if e := errorOf(t, resp); resp.StatusCode != 503 || e.Error.Code != "usage_unavailable" {
		t.Fatalf("%d %+v", resp.StatusCode, e)
	}
	if strings.Contains(g.logs.String(), "connection refused") && strings.Contains(readAll(t, resp.Body), "connection refused") {
		t.Fatal("the store's error must not reach the client")
	}
	rec := httptest.NewRecorder()
	g.gateway.OperatorUsage().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage", nil))
	if rec.Code != 503 {
		t.Fatalf("operator: %d", rec.Code)
	}
}

// newTwoModels is a metered gateway with two aliases, smart and fast, and a key a2 that may send one request a minute.
func newTwoModels(t *testing.T) *limitedGateway {
	t.Helper()
	clock := &testClock{t: time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)}
	price := `"price": {"input_per_million_usd": 100, "output_per_million_usd": 200}`
	models := `[
		{"alias": "smart", "targets": [{"provider": "mock1", "model": "upstream-large", ` + price + `}]},
		{"alias": "fast", "targets": [{"provider": "mock1", "model": "upstream-small", ` + price + `}]}
	]`
	teams := fmt.Sprintf(`[
		{"name": "team-a", "keys": [
			{"id": "a1", "sha256": %q},
			{"id": "a2", "sha256": %q, "limits": {"requests_per_minute": 1}}
		]},
		{"name": "team-b", "keys": [{"id": "b1", "sha256": %q}]}
	]`, HashKey(keyA), HashKey(keyA2), HashKey(keyB))
	return newLimitedTeams(t, models, teams, nil, mock.Faults{}, clock, usageWithClock(clock))
}

func askFor(model string) string {
	return `{"model":"` + model + `","messages":[{"role":"user","content":"what is a gateway"}]}`
}

func TestAKeySeesItsUsageByModelAndItsTeamsToo(t *testing.T) {
	g := newTwoModels(t)
	g.chat(keyA, askFor("smart"))
	g.chat(keyA, askFor("smart"))
	g.chat(keyA, askFor("fast"))
	g.chat(keyA, askFor("nope"))  // the client's mistake: no alias
	g.chat(keyA2, askFor("fast")) // a team-mate
	g.chat(keyB, askFor("smart")) // another team altogether
	_, r := g.report(keyA, "")
	type pair struct{ key, team int64 }
	got := map[string]pair{}
	var order []string
	for _, m := range r.Models {
		got[m.Model] = pair{m.Key.Requests, m.Team.Requests}
		order = append(order, m.Model)
	}
	want := map[string]pair{"fast": {1, 2}, "none": {1, 1}, "smart": {2, 2}}
	if len(got) != len(want) || strings.Join(order, ",") != "fast,none,smart" {
		t.Fatalf("models %v: %+v", order, r.Models)
	}
	for m, w := range want {
		if got[m] != w {
			t.Fatalf("%s: key and team requests %v, want %v", m, got[m], w)
		}
	}
	var sum int64
	for _, m := range r.Models {
		sum += m.Key.Requests
	}
	if sum != r.Totals.Requests {
		t.Fatalf("the models add up to %d, the key's total is %d", sum, r.Totals.Requests)
	}
}

func TestARefusedRequestIsCountedUnderTheModelItAskedFor(t *testing.T) {
	g := newTwoModels(t)
	g.chat(keyA2, askFor("smart"))
	if resp := g.chat(keyA2, askFor("fast")); resp.StatusCode != 429 {
		t.Fatal(resp.StatusCode)
	}
	_, r := g.report(keyA2, "")
	byModel := map[string]counts{}
	for _, m := range r.Models {
		byModel[m.Model] = m.Key
	}
	if byModel["smart"].OK != 1 || byModel["fast"].Refused != 1 || byModel["fast"].OK != 0 {
		t.Fatalf("%+v", byModel)
	}
}

func TestWhatAClientWritesAsAModelNeverBecomesAGroup(t *testing.T) {
	g := newTwoModels(t)
	for i := range 30 {
		g.chat(keyA, askFor(fmt.Sprintf("made-up-%d", i)))
	}
	_, r := g.report(keyA, "")
	if len(r.Models) != 1 || r.Models[0].Model != "none" || r.Models[0].Key.Requests != 30 {
		t.Fatalf("%+v", r.Models)
	}
	_, op := g.operator("")
	if len(op.Models) != 1 || strings.Contains(fmt.Sprint(op.Models), "made-up") {
		t.Fatalf("%+v", op.Models)
	}
}

func TestTheOperatorSeesModelsPerKeyAndOneDayRowPerKey(t *testing.T) {
	g := newTwoModels(t)
	g.chat(keyA, askFor("smart"))
	g.chat(keyA, askFor("fast"))
	g.chat(keyA, askFor("fast"))
	g.chat(keyA2, askFor("fast"))
	g.chat(keyB, askFor("smart"))
	g.clock.Advance(24 * time.Hour)
	g.chat(keyA, askFor("smart"))

	_, r := g.operator("")
	var rows []string
	for _, m := range r.Models {
		rows = append(rows, fmt.Sprintf("%s/%s/%s=%d", m.Team, m.Key, m.Model, m.Usage.Requests))
	}
	want := "team-a/a1/fast=2,team-a/a1/smart=2,team-a/a2/fast=1,team-b/b1/smart=1"
	if strings.Join(rows, ",") != want {
		t.Fatalf("model rows %v, want %s", rows, want)
	}
	// One row for a key and a day, whatever the number of models: the shape of this part has not changed.
	var days []string
	for _, d := range r.Days {
		days = append(days, fmt.Sprintf("%s %s/%s=%d", d.Date, d.Team, d.Key, d.Usage.Requests))
	}
	wantDays := "2026-01-01 team-a/a1=3,2026-01-01 team-a/a2=1,2026-01-01 team-b/b1=1,2026-01-02 team-a/a1=1"
	if strings.Join(days, ",") != wantDays {
		t.Fatalf("day rows %v, want %s", days, wantDays)
	}
	var sum int64
	for _, m := range r.Models {
		sum += m.Usage.Requests
	}
	if sum != r.Totals.Requests || r.Totals.Requests != 6 {
		t.Fatalf("the model rows add up to %d, the total is %+v", sum, r.Totals)
	}
	if _, only := g.operator("?team=team-b"); len(only.Models) != 1 || only.Models[0].Team != "team-b" {
		t.Fatalf("%+v", only.Models)
	}
}

func TestAnIdleGatewayReportsNoModelsAsAnEmptyList(t *testing.T) {
	g := newTwoModels(t)
	body := readAll(t, g.do(http.MethodGet, "/v1/usage", keyA, "").Body)
	if !strings.Contains(body, `"models":[]`) {
		t.Fatalf("a client should get a list, not null: %s", body)
	}
	rec := httptest.NewRecorder()
	g.gateway.OperatorUsage().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/usage", nil))
	if !strings.Contains(rec.Body.String(), `"models":[]`) {
		t.Fatalf("%s", rec.Body.String())
	}
}
