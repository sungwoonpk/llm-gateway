package gateway

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/config"
	"github.com/sungwoonpk/llm-gateway/internal/metrics"
	"github.com/sungwoonpk/llm-gateway/internal/mock"
)

const (
	keyC = "lgw-team-c-key" // a key that only some configurations know
	keyD = "lgw-team-d-key"
)

const priced = `"price": {"input_per_million_usd": 100, "output_per_million_usd": 200}`

func smartOnly() string {
	return `[{"alias": "smart", "targets": [{"provider": "mock1", "model": "upstream-large", ` + priced + `}]}]`
}

// teamsJSON writes team-a with the limits given ("null" for none) and a1 as its key, and any teams after it as given.
func teamsJSON(teamALimits string, more ...string) string {
	teams := fmt.Sprintf(`{"name": "team-a", "limits": %s, "keys": [{"id": "a1", "sha256": %q}]}`, teamALimits, HashKey(keyA))
	return "[" + strings.Join(append([]string{teams}, more...), ",") + "]"
}

func teamJSON(name, key string) string {
	return fmt.Sprintf(`{"name": %q, "keys": [{"id": "%s1", "sha256": %q}]}`, name, name, HashKey(key))
}

func (g *limitedGateway) reload(models, teams string) ([]string, error) {
	g.t.Helper()
	return g.gateway.Reload(limitedConfig(g.t, models, teams))
}

func (g *limitedGateway) mustReload(models, teams string) []string {
	g.t.Helper()
	changes, err := g.reload(models, teams)
	if err != nil {
		g.t.Fatal(err)
	}
	return changes
}

func newReloadable(t *testing.T, teams string, faults mock.Faults) *limitedGateway {
	t.Helper()
	return newLimitedTeams(t, smartOnly(), teams, nil, faults, nil)
}

func TestAKeyAddedByAReloadWorksAndAKeyRemovedByOneStops(t *testing.T) {
	g := newReloadable(t, teamsJSON(`null`, teamJSON("team-c", keyC)), mock.Faults{})
	if resp := g.chat(keyC, ask); resp.StatusCode != 200 {
		t.Fatalf("%d", resp.StatusCode)
	}
	if resp := g.chat(keyD, ask); resp.StatusCode != 401 {
		t.Fatalf("a key nobody has added: %d", resp.StatusCode)
	}
	changes := g.mustReload(smartOnly(), teamsJSON(`null`, teamJSON("team-d", keyD)))
	if resp := g.chat(keyD, ask); resp.StatusCode != 200 {
		t.Fatalf("the new key: %d", resp.StatusCode)
	}
	if resp := g.chat(keyC, ask); resp.StatusCode != 401 {
		t.Fatalf("the removed key: %d", resp.StatusCode)
	}
	if resp := g.chat(keyA, ask); resp.StatusCode != 200 {
		t.Fatalf("a key that stayed: %d", resp.StatusCode)
	}
	if strings.Join(changes, "|") != `team "team-c" removed|team "team-d" added with 1 keys` {
		t.Fatalf("changes: %v", changes)
	}
}

func TestAReloadChangesLimitsAndTheCountersGoOn(t *testing.T) {
	g := newReloadable(t, teamsJSON(`{"requests_per_minute": 2}`), mock.Faults{})
	for range 2 {
		if resp := g.chat(keyA, ask); resp.StatusCode != 200 {
			t.Fatal(resp.StatusCode)
		}
	}
	if resp := g.chat(keyA, ask); resp.StatusCode != 429 {
		t.Fatalf("over the limit: %d", resp.StatusCode)
	}

	// The same limit again: the bucket is as empty as it was, a reload does not hand out a fresh one.
	g.mustReload(smartOnly(), teamsJSON(`{"requests_per_minute": 2}`, teamJSON("team-c", keyC)))
	if resp := g.chat(keyA, ask); resp.StatusCode != 429 {
		t.Fatalf("a reload that changed nothing for team-a gave it a fresh bucket: %d", resp.StatusCode)
	}

	// A higher limit takes effect at once, on the same counter.
	g.mustReload(smartOnly(), teamsJSON(`{"requests_per_minute": 600}`))
	g.clock.Advance(time.Second) // 600 a minute refills ten a second
	resp := g.chat(keyA, ask)
	if resp.StatusCode != 200 || header(t, resp, "X-RateLimit-Limit-Requests") != 600 {
		t.Fatalf("%d %v", resp.StatusCode, resp.Header)
	}

	// A lower one too: the bucket never holds more than the new limit allows.
	g.mustReload(smartOnly(), teamsJSON(`{"requests_per_minute": 1}`))
	g.clock.Advance(time.Hour)
	if resp := g.chat(keyA, ask); resp.StatusCode != 200 {
		t.Fatalf("%d", resp.StatusCode)
	}
	if resp := g.chat(keyA, ask); resp.StatusCode != 429 {
		t.Fatalf("one a minute after the reload: %d", resp.StatusCode)
	}
}

func TestAReloadCanGiveAKeyLimitsOfItsOwn(t *testing.T) {
	g := newReloadable(t, teamsJSON(`null`), mock.Faults{})
	for range 4 {
		if resp := g.chat(keyA, ask); resp.StatusCode != 200 {
			t.Fatal(resp.StatusCode)
		}
	}
	teams := fmt.Sprintf(`[{"name": "team-a", "keys": [{"id": "a1", "sha256": %q, "limits": {"requests_per_minute": 1}}]}]`, HashKey(keyA))
	g.mustReload(smartOnly(), teams)
	if resp := g.chat(keyA, ask); resp.StatusCode != 200 {
		t.Fatalf("the first request under the new key limit: %d", resp.StatusCode)
	}
	resp := g.chat(keyA, ask)
	if e := errorOf(t, resp); resp.StatusCode != 429 || !strings.Contains(e.Error.Message, `key "a1" of team "team-a"`) {
		t.Fatalf("%d %+v", resp.StatusCode, e)
	}
	// And the usage report echoes the new limits.
	_, r := g.report(keyA, "")
	if string(r.Limits["key"]) == "null" {
		t.Fatalf("the report still shows the old limits: %s", r.Limits)
	}
}

func TestAReloadChangesWhichModelsExistAndWhoMayUseThem(t *testing.T) {
	g := newReloadable(t, teamsJSON(`null`), mock.Faults{})
	extra := `{"alias": "extra", "targets": [{"provider": "mock1", "model": "upstream-small", ` + priced + `}]}`
	if resp := g.chat(keyA, strings.Replace(ask, "smart", "extra", 1)); resp.StatusCode != 404 {
		t.Fatalf("before: %d", resp.StatusCode)
	}
	changes := g.mustReload(`[`+extra+`, `+smartOnly()[1:], teamsJSON(`null`))
	if resp := g.chat(keyA, strings.Replace(ask, "smart", "extra", 1)); resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "mock1" {
		t.Fatalf("a model added by a reload: %d", resp.StatusCode)
	}
	if strings.Join(changes, "|") != `model "extra" added` {
		t.Fatalf("changes: %v", changes)
	}
	if resp := g.do(http.MethodGet, "/v1/models", keyA, ""); !strings.Contains(readAll(t, resp.Body), `"extra"`) {
		t.Fatal("the model list does not show the new model")
	}

	// A model taken away is a 404 again, and a team restricted to one model cannot reach the other.
	g.mustReload(`[`+extra+`]`, teamsJSON(`null`))
	if resp := g.chat(keyA, ask); resp.StatusCode != 404 {
		t.Fatalf("a model removed by a reload: %d", resp.StatusCode)
	}
	restricted := fmt.Sprintf(`[{"name": "team-a", "models": ["extra"], "keys": [{"id": "a1", "sha256": %q}]}]`, HashKey(keyA))
	g.mustReload(`[`+extra+`, `+smartOnly()[1:], restricted)
	if resp := g.chat(keyA, ask); resp.StatusCode != 404 {
		t.Fatalf("a model the team no longer may use: %d", resp.StatusCode)
	}
	if resp := g.chat(keyA, strings.Replace(ask, "smart", "extra", 1)); resp.StatusCode != 200 {
		t.Fatalf("%d", resp.StatusCode)
	}
}

func TestAReloadChangesPricesForTheNextRequestOnly(t *testing.T) {
	g := newReloadable(t, teamsJSON(`{"budget_usd": 0.05}`), mock.Faults{})
	body := askWith(`"max_tokens": 20,`)
	prompt := int64(len(`[{"role":"user","content":"what is a gateway"}]`)+3) / 4
	resp := g.chat(keyA, body)
	if got, want := resp.Header.Get("X-Budget-Remaining-Usd"), fmt.Sprintf("%.6f", float64(50000-(prompt*100+20*200))/1e6); got != want {
		t.Fatalf("%q, want %s", got, want)
	}
	cheaper := `[{"alias": "smart", "targets": [{"provider": "mock1", "model": "upstream-large", "price": {"input_per_million_usd": 10, "output_per_million_usd": 20}}]}]`
	g.mustReload(cheaper, teamsJSON(`{"budget_usd": 0.05}`))
	u := usageOfAnswer(t, readAll(t, resp.Body)) // the first request, settled at the old price
	spent := int64(u.PromptTokens)*100 + int64(u.CompletionTokens)*200
	resp = g.chat(keyA, body)
	want := 50000 - spent - (prompt*10 + 20*20) // this request reserves at the new price
	if got := resp.Header.Get("X-Budget-Remaining-Usd"); got != fmt.Sprintf("%.6f", float64(want)/1e6) {
		t.Fatalf("%q, want %.6f", got, float64(want)/1e6)
	}
}

func TestARequestThatIsRunningFinishesUnderTheConfigurationItStartedWith(t *testing.T) {
	g := newReloadable(t, teamsJSON(`null`, teamJSON("team-c", keyC)), mock.Faults{LatencyMs: 400})
	done := make(chan int, 1)
	go func() { done <- g.chat(keyC, ask).StatusCode }()
	deadline := time.Now().Add(2 * time.Second)
	for g.mock.Stats().Requests == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	g.mustReload(smartOnly(), teamsJSON(`null`)) // team-c and its key are gone while its request is at the provider
	if code := <-done; code != 200 {
		t.Fatalf("a request that was running when its key was removed: %d", code)
	}
	if resp := g.chat(keyC, ask); resp.StatusCode != 401 {
		t.Fatalf("the next one: %d", resp.StatusCode)
	}
}

func TestAReloadOfSomethingThatNeedsARestartIsRefusedAndChangesNothing(t *testing.T) {
	g := newReloadable(t, teamsJSON(`null`, teamJSON("team-c", keyC)), mock.Faults{})
	// A changed provider address and a changed listen address, together with a team that would be added.
	cfg, err := config.Parse([]byte(fmt.Sprintf(`{
		"listen": "127.0.0.1:9999",
		"providers": [{"name": "mock1", "base_url": "http://127.0.0.1:2"}],
		"models": %s,
		"teams": %s
	}`, smartOnly(), teamsJSON(`null`, teamJSON("team-d", keyD)))))
	if err != nil {
		t.Fatal(err)
	}
	changes, err := g.gateway.Reload(cfg)
	var re *RestartError
	if !errors.As(err, &re) || strings.Join(re.Sections, ",") != "listen,providers" || changes != nil {
		t.Fatalf("%v %v", changes, err)
	}
	if !strings.Contains(err.Error(), "need a restart") || !strings.Contains(err.Error(), "has not changed") {
		t.Fatalf("the error should say what to do and that nothing changed: %v", err)
	}
	if resp := g.chat(keyD, ask); resp.StatusCode != 401 {
		t.Fatalf("a refused reload added a team: %d", resp.StatusCode)
	}
	if resp := g.chat(keyC, ask); resp.StatusCode != 200 {
		t.Fatalf("a refused reload removed a team: %d", resp.StatusCode)
	}
}

func TestAReloadThatChangesNothingSaysSo(t *testing.T) {
	g := newReloadable(t, teamsJSON(`null`), mock.Faults{})
	if changes := g.mustReload(smartOnly(), teamsJSON(`null`)); len(changes) != 0 {
		t.Fatalf("%v", changes)
	}
}

func TestCircuitBreakersAndUsageSurviveAReload(t *testing.T) {
	g := newMetered(t, `null`, `null`, `null`)
	g.chat(keyA, ask)
	g.chat(keyA, ask)
	g.mock.SetFaults(mock.Faults{ErrorRate: 1, ErrorStatus: 500})
	g.chat(keyA, ask)
	before := g.gateway.Router().Status()
	g.mustReload(smartOnly(), teamsJSON(`null`))
	if after := g.gateway.Router().Status(); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Fatalf("a reload touched the breakers: %v then %v", before, after)
	}
	if _, r := g.report(keyA, ""); r.Totals.Requests != 3 || r.Totals.OK != 2 || r.Totals.Failed != 1 {
		t.Fatalf("the ledger lost what it had counted: %+v", r.Totals)
	}
}

func TestReloadingWhileRequestsFlowIsSafe(t *testing.T) {
	g := newReloadable(t, teamsJSON(`{"requests_per_minute": 100000}`, teamJSON("team-c", keyC)), mock.Faults{})
	withC := teamsJSON(`{"requests_per_minute": 100000}`, teamJSON("team-c", keyC))
	withD := teamsJSON(`{"requests_per_minute": 50000}`, teamJSON("team-d", keyD))
	var stop atomic.Bool
	var wg sync.WaitGroup
	var bad atomic.Int64
	for i := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			key := []string{keyA, keyC, keyD}[i%3]
			for !stop.Load() {
				switch code := g.chat(key, ask).StatusCode; code {
				case 200, 401: // the key may or may not exist at this moment
				default:
					bad.Add(1)
				}
			}
		}()
	}
	for i := range 40 {
		teams := withC
		if i%2 == 1 {
			teams = withD
		}
		g.mustReload(smartOnly(), teams)
		time.Sleep(2 * time.Millisecond)
	}
	stop.Store(true)
	wg.Wait()
	if bad.Load() != 0 {
		t.Fatalf("%d requests got a status other than 200 or 401 while the configuration was being replaced", bad.Load())
	}
}

func TestTwoReloadsAtOnceAreSerialised(t *testing.T) {
	g := newReloadable(t, teamsJSON(`null`), mock.Faults{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := g.reload(smartOnly(), teamsJSON(`null`, teamJSON("team-c", keyC))); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if resp := g.chat(keyC, ask); resp.StatusCode != 200 {
		t.Fatalf("%d", resp.StatusCode)
	}
}

func TestARunningRequestIsCountedAtThePriceItStartedWith(t *testing.T) {
	g := newReloadable(t, teamsJSON(`{"budget_usd": 1}`), mock.Faults{LatencyMs: 400})
	done := make(chan counts, 1)
	go func() {
		resp := g.chat(keyA, askWith(`"max_tokens": 20,`))
		u := usageOfAnswer(t, readAll(t, resp.Body))
		done <- counts{PromptTokens: int64(u.PromptTokens), CompletionTokens: int64(u.CompletionTokens)}
	}()
	deadline := time.Now().Add(2 * time.Second)
	for g.mock.Stats().Requests == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	free := `[{"alias": "smart", "targets": [{"provider": "mock1", "model": "upstream-large", "price": {"input_per_million_usd": 1, "output_per_million_usd": 1}}]}]`
	g.mustReload(free, teamsJSON(`{"budget_usd": 1}`)) // the price falls a hundredfold while the request is at the provider
	used := <-done
	_, r := g.report(keyA, "")
	want := float64(used.PromptTokens*100+used.CompletionTokens*200) / 1e6
	if r.Totals.CostUSD != want {
		t.Fatalf("cost $%v, want $%v: the request started at the old price", r.Totals.CostUSD, want)
	}
	// The budget was settled at that price too: the next request sees what the first one really cost, and reserves at
	// the new price.
	prompt := int64(len(`[{"role":"user","content":"what is a gateway"}]`)+3) / 4
	resp := g.chat(keyA, askWith(`"max_tokens": 20,`))
	spent := used.PromptTokens*100 + used.CompletionTokens*200
	wantLeft := 1_000_000 - spent - (prompt + 20)
	if got := resp.Header.Get("X-Budget-Remaining-Usd"); got != fmt.Sprintf("%.6f", float64(wantLeft)/1e6) {
		t.Fatalf("budget left %q, want %.6f", got, float64(wantLeft)/1e6)
	}
}

// slowRequest sends a chat request whose body arrives in two parts, and calls between while the gateway has read the
// first part, which is after it has authenticated the key. It returns the status of the answer.
func slowRequest(t *testing.T, g *limitedGateway, key string, between func()) int {
	t.Helper()
	pr, pw := io.Pipe()
	req, err := http.NewRequest(http.MethodPost, g.gw.URL+"/v1/chat/completions", pr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+key)
	done := make(chan int, 1)
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Error(err)
			done <- 0
			return
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		done <- resp.StatusCode
	}()
	_, _ = io.WriteString(pw, `{"model":"smart","messages":[{"role":"user",`)
	time.Sleep(150 * time.Millisecond) // the gateway is now waiting for the rest of the body
	between()
	_, _ = io.WriteString(pw, `"content":"what is a gateway"}]}`)
	_ = pw.Close()
	return <-done
}

func TestARequestStillBeingReadWhenAReloadHappensKeepsTheConfigurationItStartedWith(t *testing.T) {
	t.Run("a model removed meanwhile", func(t *testing.T) {
		g := newReloadable(t, teamsJSON(`null`), mock.Faults{})
		other := `[{"alias": "other", "targets": [{"provider": "mock1", "model": "upstream-large", ` + priced + `}]}]`
		if code := slowRequest(t, g, keyA, func() { g.mustReload(other, teamsJSON(`null`)) }); code != 200 {
			t.Fatalf("%d: the request named a model that existed when it began", code)
		}
		if resp := g.chat(keyA, ask); resp.StatusCode != 404 {
			t.Fatalf("the next request: %d", resp.StatusCode)
		}
	})
	t.Run("a model taken from the team meanwhile", func(t *testing.T) {
		extra := `{"alias": "extra", "targets": [{"provider": "mock1", "model": "upstream-small", ` + priced + `}]}`
		models := `[` + smartOnly()[1:len(smartOnly())-1] + `,` + extra + `]`
		g := newLimitedTeams(t, models, teamsJSON(`null`), nil, mock.Faults{}, nil)
		onlyExtra := fmt.Sprintf(`[{"name": "team-a", "models": ["extra"], "keys": [{"id": "a1", "sha256": %q}]}]`, HashKey(keyA))
		if code := slowRequest(t, g, keyA, func() { g.mustReload(models, onlyExtra) }); code != 200 {
			t.Fatalf("%d: the team could use the model when the request began", code)
		}
		if resp := g.chat(keyA, ask); resp.StatusCode != 404 {
			t.Fatalf("the next request: %d", resp.StatusCode)
		}
	})
	t.Run("a limit tightened meanwhile", func(t *testing.T) {
		g := newReloadable(t, teamsJSON(`{"budget_usd": 1}`), mock.Faults{})
		tiny := teamsJSON(`{"budget_usd": 0.000001}`)
		if code := slowRequest(t, g, keyA, func() { g.mustReload(smartOnly(), tiny) }); code != 200 {
			t.Fatalf("%d: the limits are those of the configuration the request began under", code)
		}
		if resp := g.chat(keyA, ask); resp.StatusCode != 429 {
			t.Fatalf("the next request meets the new budget: %d", resp.StatusCode)
		}
	})
}

func TestEveryReloadIsCountedByHowItEnded(t *testing.T) {
	m := metrics.New()
	g := newLimitedTeams(t, smartOnly(), teamsJSON(`null`), nil, mock.Faults{}, nil, func(gw *Gateway) { gw.SetTelemetry(m, nil) })

	g.mustReload(smartOnly(), teamsJSON(`null`, teamJSON("team-c", keyC))) // ok
	g.mustReload(smartOnly(), teamsJSON(`null`))                           // ok again

	restart := limitedConfig(t, smartOnly(), teamsJSON(`null`))
	restart.Listen = "127.0.0.1:9999"
	if _, err := g.gateway.Reload(restart); err == nil {
		t.Fatal("a changed listen address should need a restart")
	}

	broken := limitedConfig(t, smartOnly(), teamsJSON(`null`))
	broken.Models[0].Targets[0].Provider = "nowhere" // Parse would have refused it; Reload must not trust that
	if _, err := g.gateway.Reload(broken); err == nil {
		t.Fatal("a model with no provider should not load")
	}

	g.gateway.RejectReload()

	page := scrape(t, m)
	for _, want := range []string{
		`llm_gateway_config_reloads_total{result="ok"} 2`,
		`llm_gateway_config_reloads_total{result="needs_restart"} 1`,
		`llm_gateway_config_reloads_total{result="failed"} 1`,
		`llm_gateway_config_reloads_total{result="invalid"} 1`,
	} {
		if !strings.Contains(page, want) {
			t.Fatalf("missing %s in:\n%s", want, page)
		}
	}
	if resp := g.chat(keyA, ask); resp.StatusCode != 200 {
		t.Fatalf("a failed reload left the gateway unable to serve: %d", resp.StatusCode)
	}
}
