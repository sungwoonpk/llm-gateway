package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const hashA = "5e884898da28047151d0e56f8dc6292773603d0d6aabbdd62a11ef721d1542d8"
const hashB = "6b86b273ff34fce19d6b804eff5a3f5747ada4eaa22f1d49c01e52ddb7875b4b"

func valid() string {
	return `{
	  "providers": [{"name": "p1", "base_url": "http://127.0.0.1:9001/v1/"}],
	  "models": [{"alias": "smart", "targets": [{"provider": "p1", "model": "m"}]}],
	  "teams": [{"name": "t1", "models": ["smart"], "keys": [{"id": "k1", "sha256": "` + hashA + `"}]}]
	}`
}

func TestParseAppliesDefaults(t *testing.T) {
	c, err := Parse([]byte(valid()))
	if err != nil {
		t.Fatal(err)
	}
	p := c.Providers[0]
	if c.Listen != defaultListen || c.MaxBodyBytes != defaultMaxBody || c.ShutdownTimeout.Duration != defaultShutdown {
		t.Fatalf("top-level defaults missing: %+v", c)
	}
	if p.Type != ProviderTypeOpenAI || p.RequestTimeout.Duration != defaultRequestTimeout || p.StreamIdleTimeout.Duration != defaultStreamIdle {
		t.Fatalf("provider defaults missing: %+v", p)
	}
	if p.BaseURL != "http://127.0.0.1:9001/v1" {
		t.Fatalf("trailing slash kept: %q", p.BaseURL)
	}
}

func TestParseReadsDurations(t *testing.T) {
	body := strings.Replace(valid(), `"base_url"`, `"request_timeout": "5s", "stream_idle_timeout": "250ms", "base_url"`, 1)
	c, err := Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if c.Providers[0].RequestTimeout.Duration != 5*time.Second || c.Providers[0].StreamIdleTimeout.Duration != 250*time.Millisecond {
		t.Fatalf("%+v", c.Providers[0])
	}
}

func TestParseRejects(t *testing.T) {
	cases := map[string]struct {
		body string
		want string
	}{
		"unknown field":      {strings.Replace(valid(), `"providers"`, `"provders": [], "providers"`, 1), "unknown field"},
		"trailing data":      {valid() + ` {}`, "unexpected data"},
		"not json":           {`listen: x`, "invalid character"},
		"bad duration":       {strings.Replace(valid(), `"base_url"`, `"request_timeout": "soon", "base_url"`, 1), "invalid duration"},
		"number duration":    {strings.Replace(valid(), `"base_url"`, `"request_timeout": 5, "base_url"`, 1), "must be a string"},
		"negative duration":  {strings.Replace(valid(), `"base_url"`, `"request_timeout": "-1s", "base_url"`, 1), "must be positive"},
		"unknown type":       {strings.Replace(valid(), `"base_url"`, `"type": "carrier-pigeon", "base_url"`, 1), "unknown type"},
		"bad url":            {strings.Replace(valid(), `http://127.0.0.1:9001/v1/`, `ftp://nowhere`, 1), "http or https"},
		"unknown provider":   {strings.Replace(valid(), `"provider": "p1"`, `"provider": "p9"`, 1), `provider "p9" is not defined`},
		"unknown team model": {strings.Replace(valid(), `"models": ["smart"]`, `"models": ["ghost"]`, 1), `model "ghost" is not defined`},
		"short hash":         {strings.Replace(valid(), hashA, "abc", 1), "64 lower-case hex"},
		"upper-case hash":    {strings.Replace(valid(), hashA, strings.ToUpper(hashA), 1), "64 lower-case hex"},
		"no key":             {strings.Replace(valid(), `"keys": [{"id": "k1", "sha256": "`+hashA+`"}]`, `"keys": []`, 1), "at least one key"},
		"tiny body limit":    {strings.Replace(valid(), `"providers"`, `"max_body_bytes": 10, "providers"`, 1), "max_body_bytes"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := Parse([]byte(tc.body))
			if err == nil {
				t.Fatal("expected an error")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestValidateReportsEverythingAtOnce(t *testing.T) {
	_, err := Parse([]byte(`{"providers": [{"name": "", "base_url": "x"}], "models": [], "teams": []}`))
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{"name is required", "http or https", "at least one model", "at least one team"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
}

func TestDuplicates(t *testing.T) {
	dupProvider := strings.Replace(valid(), `"providers": [`, `"providers": [{"name": "p1", "base_url": "http://x"},`, 1)
	dupModel := strings.Replace(valid(), `"models": [`, `"models": [{"alias": "smart", "targets": [{"provider": "p1", "model": "m"}]},`, 1)
	dupTeam := strings.Replace(valid(), `"teams": [`, `"teams": [{"name": "t1", "keys": [{"id": "z", "sha256": "`+hashB+`"}]},`, 1)
	dupKey := strings.Replace(valid(), `"teams": [`, `"teams": [{"name": "t2", "keys": [{"id": "z", "sha256": "`+hashA+`"}]},`, 1)
	for name, tc := range map[string]struct{ body, want string }{
		"provider": {dupProvider, "defined twice"},
		"model":    {dupModel, "defined twice"},
		"team":     {dupTeam, "defined twice"},
		"key":      {dupKey, "already belongs to"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.body)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestLoad(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "c.json")
	if err := os.WriteFile(path, []byte(valid()), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("expected an error for a missing file")
	}
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(bad); err == nil || !strings.Contains(err.Error(), "bad.json") {
		t.Fatalf("the error should name the file: %v", err)
	}
	huge := filepath.Join(dir, "huge.json")
	if err := os.WriteFile(huge, []byte(strings.Repeat(" ", maxConfigBytes+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(huge); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("expected a size error: %v", err)
	}
}

func TestDurationRoundTrip(t *testing.T) {
	b, err := Duration{90 * time.Second}.MarshalJSON()
	if err != nil || string(b) != `"1m30s"` {
		t.Fatalf("%s %v", b, err)
	}
}

// The example file is documentation, and documentation that stops loading is worse than none.
func TestTheExampleConfigurationLoads(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "examples", "gateway.json"))
	if err != nil {
		t.Fatal(err)
	}
	filled := strings.Replace(string(b), "REPLACE-WITH-THE-OUTPUT-OF-keygen", hashA, 1)
	if filled == string(b) {
		t.Fatal("the placeholder for the key hash has changed")
	}
	if _, err := Parse([]byte(filled)); err != nil {
		t.Fatal(err)
	}
	// Left as it is, the placeholder must be refused: a copied example must not start with a usable key.
	if _, err := Parse(b); err == nil || !strings.Contains(err.Error(), "64 lower-case hex") {
		t.Fatalf("the unedited example should be refused: %v", err)
	}
}

func TestRoutingDefaults(t *testing.T) {
	c, err := Parse([]byte(valid()))
	if err != nil {
		t.Fatal(err)
	}
	r := c.Routing
	if r.MaxAttemptsPerTarget != 2 || r.MaxTotalAttempts != 4 || r.BackoffInitial.Duration != 100*time.Millisecond || r.BackoffMax.Duration != 2*time.Second ||
		r.BreakerFailures != 5 || r.BreakerOpenFor.Duration != 30*time.Second || r.RetryBudgetRatio == nil || *r.RetryBudgetRatio != 0.1 || r.RetryBudgetMax != 10 {
		t.Fatalf("%+v", r)
	}
}

func TestRoutingCanBeSet(t *testing.T) {
	body := strings.Replace(valid(), `"providers"`, `"routing": {"max_attempts_per_target": 1, "max_total_attempts": 9, "backoff_initial": "10ms", "backoff_max": "1s",
		"breaker_failures": 3, "breaker_open_for": "5s", "retry_budget_ratio": 0, "retry_budget_max": 2}, "providers"`, 1)
	c, err := Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	r := c.Routing
	if r.MaxAttemptsPerTarget != 1 || r.MaxTotalAttempts != 9 || r.BackoffInitial.Duration != 10*time.Millisecond || r.BreakerFailures != 3 ||
		r.BreakerOpenFor.Duration != 5*time.Second || *r.RetryBudgetRatio != 0 || r.RetryBudgetMax != 2 {
		t.Fatalf("%+v: a ratio of zero is a setting, not a missing value", r)
	}
}

func TestRoutingIsValidated(t *testing.T) {
	cases := map[string]struct{ routing, want string }{
		"negative attempts":      {`"max_attempts_per_target": -1`, "max_attempts_per_target"},
		"negative total":         {`"max_total_attempts": -1`, "max_total_attempts"},
		"negative breaker":       {`"breaker_failures": -2`, "breaker_failures"},
		"backoff out of order":   {`"backoff_initial": "5s", "backoff_max": "1s"`, "backoff_initial"},
		"ratio above one":        {`"retry_budget_ratio": 1.5`, "retry_budget_ratio"},
		"negative ratio":         {`"retry_budget_ratio": -0.1`, "retry_budget_ratio"},
		"budget below one retry": {`"retry_budget_max": -3`, "retry_budget_max"},
		"unknown routing field":  {`"max_retries": 3`, "unknown field"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			body := strings.Replace(valid(), `"providers"`, `"routing": {`+tc.routing+`}, "providers"`, 1)
			if _, err := Parse([]byte(body)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestChains(t *testing.T) {
	two := strings.Replace(valid(), `"providers": [`, `"providers": [{"name": "p2", "type": "anthropic", "base_url": "http://y", "default_max_tokens": 777},`, 1)
	two = strings.Replace(two, `"targets": [{"provider": "p1", "model": "m"}]`, `"targets": [{"provider": "p1", "model": "m"}, {"provider": "p2", "model": "claude"}]`, 1)
	c, err := Parse([]byte(two))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Models[0].Targets; len(got) != 2 || got[0].Provider != "p1" || got[1] != (Target{Provider: "p2", Model: "claude"}) {
		t.Fatalf("%+v", got)
	}
	if c.Providers[0].Type != ProviderTypeAnthropic || c.Providers[0].DefaultMaxTokens != 777 {
		t.Fatalf("%+v", c.Providers[0])
	}
}

func TestChainsAreValidated(t *testing.T) {
	cases := map[string]struct{ body, want string }{
		"no targets":               {strings.Replace(valid(), `"targets": [{"provider": "p1", "model": "m"}]`, `"targets": []`, 1), "at least one target"},
		"target without model":     {strings.Replace(valid(), `"model": "m"`, `"model": ""`, 1), "model is required"},
		"same target twice":        {strings.Replace(valid(), `"targets": [{"provider": "p1", "model": "m"}]`, `"targets": [{"provider": "p1", "model": "m"}, {"provider": "p1", "model": "m"}]`, 1), "appear twice"},
		"max tokens on openai":     {strings.Replace(valid(), `"base_url"`, `"default_max_tokens": 10, "base_url"`, 1), "default_max_tokens"},
		"negative max tokens":      {strings.Replace(valid(), `"base_url"`, `"type": "anthropic", "default_max_tokens": -1, "base_url"`, 1), "default_max_tokens"},
		"negative slow_after":      {strings.Replace(valid(), `"base_url"`, `"slow_after": "-1s", "base_url"`, 1), "positive"},
		"slow_after past timeout":  {strings.Replace(valid(), `"base_url"`, `"request_timeout": "5s", "slow_after": "5s", "base_url"`, 1), "slow_after"},
		"hedge without slow_after": {strings.Replace(valid(), `"base_url"`, `"hedge": true, "base_url"`, 1), "hedge needs slow_after"},
		"slow_after past default":  {strings.Replace(valid(), `"base_url"`, `"slow_after": "2m", "base_url"`, 1), "slow_after"},
		"old single-provider form": {strings.Replace(valid(), `"targets": [{"provider": "p1", "model": "m"}]`, `"provider": "p1", "model": "m"`, 1), "unknown field"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.body)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
	same := strings.Replace(valid(), `"targets": [{"provider": "p1", "model": "m"}]`, `"targets": [{"provider": "p1", "model": "m"}, {"provider": "p1", "model": "other"}]`, 1)
	if _, err := Parse([]byte(same)); err != nil {
		t.Fatalf("the same provider with a different model is a legitimate chain: %v", err)
	}
}

func TestSlowAfterIsOptionalAndPerProvider(t *testing.T) {
	c, err := Parse([]byte(valid()))
	if err != nil || c.Providers[0].SlowAfter.Duration != 0 {
		t.Fatalf("off by default: %v %v", err, c.Providers[0].SlowAfter)
	}
	c, err = Parse([]byte(strings.Replace(valid(), `"base_url"`, `"request_timeout": "10s", "slow_after": "2s", "base_url"`, 1)))
	if err != nil || c.Providers[0].SlowAfter.Duration != 2*time.Second {
		t.Fatalf("%v %v", err, c.Providers[0].SlowAfter)
	}
}

func TestHedgeIsOffUnlessAsked(t *testing.T) {
	c, err := Parse([]byte(strings.Replace(valid(), `"base_url"`, `"slow_after": "1s", "base_url"`, 1)))
	if err != nil || c.Providers[0].Hedge {
		t.Fatalf("%v hedge=%v", err, c.Providers[0].Hedge)
	}
	c, err = Parse([]byte(strings.Replace(valid(), `"base_url"`, `"slow_after": "1s", "hedge": true, "base_url"`, 1)))
	if err != nil || !c.Providers[0].Hedge {
		t.Fatalf("%v hedge=%v", err, c.Providers[0].Hedge)
	}
}

func withTeamLimits(limits, price string) string {
	body := strings.Replace(valid(), `"keys"`, `"limits": `+limits+`, "keys"`, 1)
	if price != "" {
		body = strings.Replace(body, `"model": "m"`, `"model": "m", "price": `+price, 1)
	}
	return body
}

func TestLimiterDefaults(t *testing.T) {
	c, err := Parse([]byte(valid()))
	if err != nil {
		t.Fatal(err)
	}
	l := c.Limiter
	if l.Redis != nil || l.OnRedisError != "local" || l.RetryRedisAfter.Duration != 2*time.Second || l.DefaultMaxOutputTokens != 1024 {
		t.Fatalf("%+v", l)
	}
	if c.Teams[0].Limits != nil {
		t.Fatal("a team without limits should have none")
	}
}

func TestRedisSettings(t *testing.T) {
	body := strings.Replace(valid(), `"providers"`, `"limiter": {"redis": {"addr": "redis:6379", "password_env": "REDIS_PASSWORD"}, "on_redis_error": "deny", "retry_redis_after": "5s"}, "providers"`, 1)
	c, err := Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	r := c.Limiter.Redis
	if r == nil || r.Addr != "redis:6379" || r.KeyPrefix != "llm-gateway" || r.Timeout.Duration != 50*time.Millisecond || r.PasswordEnv != "REDIS_PASSWORD" {
		t.Fatalf("%+v", r)
	}
	if c.Limiter.OnRedisError != "deny" || c.Limiter.RetryRedisAfter.Duration != 5*time.Second {
		t.Fatalf("%+v", c.Limiter)
	}
}

func TestTeamLimits(t *testing.T) {
	body := withTeamLimits(`{"requests_per_minute": 60, "tokens_per_minute": 20000, "budget_usd": 5}`,
		`{"input_per_million_usd": 0.15, "output_per_million_usd": 0.6}`)
	c, err := Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	l := c.Teams[0].Limits
	if l.RequestsPerMinute != 60 || l.TokensPerMinute != 20000 || l.BudgetUSD != 5 || l.BudgetPeriod != "day" {
		t.Fatalf("%+v", l)
	}
	if p := c.Models[0].Targets[0].Price; p == nil || p.InputPerMillion != 0.15 || p.OutputPerMillion != 0.6 {
		t.Fatalf("%+v", p)
	}
}

func withKeyLimits(limits, price string) string {
	body := strings.Replace(valid(), `"sha256"`, `"limits": `+limits+`, "sha256"`, 1)
	if price != "" {
		body = strings.Replace(body, `"model": "m"`, `"model": "m", "price": `+price, 1)
	}
	return body
}

func TestKeyLimits(t *testing.T) {
	body := withKeyLimits(`{"requests_per_minute": 10, "budget_usd": 2}`, `{"input_per_million_usd": 1, "output_per_million_usd": 2}`)
	c, err := Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	l := c.Teams[0].Keys[0].Limits
	if l == nil || l.RequestsPerMinute != 10 || l.BudgetUSD != 2 || l.BudgetPeriod != "day" {
		t.Fatalf("%+v", l)
	}
	if c.Teams[0].Limits != nil {
		t.Fatal("limits on a key must not give the team any")
	}
	plain, err := Parse([]byte(valid()))
	if err != nil || plain.Teams[0].Keys[0].Limits != nil {
		t.Fatalf("a key without limits should have none: %v", err)
	}
}

func TestKeyLimitsAreValidated(t *testing.T) {
	price := `{"input_per_million_usd": 1, "output_per_million_usd": 2}`
	for name, tc := range map[string]struct{ body, want string }{
		"negative limit":       {withKeyLimits(`{"tokens_per_minute": -5}`, ""), `key "k1": limits must not be negative`},
		"unknown period":       {withKeyLimits(`{"budget_usd": 1, "budget_period": "week"}`, price), `"day" or "month"`},
		"period without sum":   {withKeyLimits(`{"budget_period": "month"}`, ""), `key "k1": budget_period is set`},
		"budget without price": {withKeyLimits(`{"budget_usd": 1}`, ""), `key "k1" has a budget, so model "smart"`},
		"unknown limit field":  {withKeyLimits(`{"rpm": 5}`, ""), "unknown field"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.body)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestAKeyBudgetOnlyNeedsPricesForTheModelsItsTeamMayUse(t *testing.T) {
	body := `{
	  "providers": [{"name": "p1", "base_url": "http://127.0.0.1:9001/v1"}],
	  "models": [
	    {"alias": "cheap", "targets": [{"provider": "p1", "model": "m", "price": {"input_per_million_usd": 1, "output_per_million_usd": 2}}]},
	    {"alias": "other", "targets": [{"provider": "p1", "model": "n"}]}
	  ],
	  "teams": [{"name": "t1", "models": ["cheap"], "keys": [{"id": "k1", "sha256": "` + hashA + `", "limits": {"budget_usd": 1}}]}]
	}`
	if _, err := Parse([]byte(body)); err != nil {
		t.Fatalf("the model without a price is not reachable through this key: %v", err)
	}
	all := strings.Replace(body, `"models": ["cheap"], `, "", 1)
	if _, err := Parse([]byte(all)); err == nil || !strings.Contains(err.Error(), `model "other"`) {
		t.Fatalf("a key whose team may use every model needs every price: %v", err)
	}
}

func TestKeyIDsAreUniqueWithinATeam(t *testing.T) {
	two := strings.Replace(valid(), `{"id": "k1", "sha256": "`+hashA+`"}`, `{"id": "k1", "sha256": "`+hashA+`"}, {"id": "k1", "sha256": "`+hashB+`"}`, 1)
	if _, err := Parse([]byte(two)); err == nil || !strings.Contains(err.Error(), `key id "k1" is used twice`) {
		t.Fatalf("error = %v", err)
	}
	// The same id in two teams is fine: usage and limits are kept by team and id.
	other := strings.Replace(valid(), `"teams": [`, `"teams": [{"name": "t0", "keys": [{"id": "k1", "sha256": "`+hashB+`"}]}, `, 1)
	if _, err := Parse([]byte(other)); err != nil {
		t.Fatalf("the same key id in two teams should be allowed: %v", err)
	}
}

func TestLimitSettingsAreValidated(t *testing.T) {
	price := `{"input_per_million_usd": 1, "output_per_million_usd": 2}`
	for name, tc := range map[string]struct{ body, want string }{
		"bad redis policy":     {strings.Replace(valid(), `"providers"`, `"limiter": {"on_redis_error": "shrug"}, "providers"`, 1), "on_redis_error"},
		"redis without port":   {strings.Replace(valid(), `"providers"`, `"limiter": {"redis": {"addr": "localhost"}}, "providers"`, 1), "host:port"},
		"negative redis db":    {strings.Replace(valid(), `"providers"`, `"limiter": {"redis": {"addr": "h:1", "db": -1}}, "providers"`, 1), "db must not"},
		"negative limit":       {withTeamLimits(`{"requests_per_minute": -1}`, ""), "must not be negative"},
		"unknown period":       {withTeamLimits(`{"budget_usd": 1, "budget_period": "week"}`, price), `"day" or "month"`},
		"period without sum":   {withTeamLimits(`{"budget_period": "month"}`, ""), "budget_usd is not"},
		"budget without price": {withTeamLimits(`{"budget_usd": 1}`, ""), "needs a price"},
		"negative price":       {withTeamLimits(`{"budget_usd": 1}`, `{"input_per_million_usd": -1, "output_per_million_usd": 2}`), "prices must not be negative"},
		"unknown limit field":  {withTeamLimits(`{"rpm": 5}`, ""), "unknown field"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.body)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestOnlyTheModelsATeamCanReachNeedPrices(t *testing.T) {
	body := `{
	  "providers": [{"name": "p1", "base_url": "http://127.0.0.1:9001/v1"}],
	  "models": [
	    {"alias": "cheap", "targets": [{"provider": "p1", "model": "m", "price": {"input_per_million_usd": 1, "output_per_million_usd": 2}}]},
	    {"alias": "other", "targets": [{"provider": "p1", "model": "n"}]}
	  ],
	  "teams": [{"name": "t1", "models": ["cheap"], "limits": {"budget_usd": 1}, "keys": [{"id": "k1", "sha256": "` + hashA + `"}]}]
	}`
	if _, err := Parse([]byte(body)); err != nil {
		t.Fatalf("the model without a price is not reachable by this team: %v", err)
	}
	all := strings.Replace(body, `"models": ["cheap"], `, "", 1)
	if _, err := Parse([]byte(all)); err == nil || !strings.Contains(err.Error(), `model "other"`) {
		t.Fatalf("a team that can use every model needs every price: %v", err)
	}
}

func withObservability(block string) string {
	return strings.Replace(valid(), `"providers"`, `"observability": `+block+`, "providers"`, 1)
}

func TestObservabilityIsOffByDefault(t *testing.T) {
	c, err := Parse([]byte(valid()))
	if err != nil {
		t.Fatal(err)
	}
	if c.Observability.MetricsListen != "" || c.Observability.Tracing != nil {
		t.Fatalf("%+v", c.Observability)
	}
}

func TestObservabilitySettings(t *testing.T) {
	c, err := Parse([]byte(withObservability(`{"metrics_listen": "0.0.0.0:9464", "tracing": {"otlp_endpoint": "http://tempo:4318"}}`)))
	if err != nil {
		t.Fatal(err)
	}
	o := c.Observability
	if o.MetricsListen != "0.0.0.0:9464" || o.Tracing.OTLPEndpoint != "http://tempo:4318" || o.Tracing.ServiceName != "llm-gateway" || *o.Tracing.SampleRatio != 1 {
		t.Fatalf("%+v %+v", o, o.Tracing)
	}
	c, err = Parse([]byte(withObservability(`{"tracing": {"otlp_endpoint": "https://otel.example:4318", "service_name": "gw-eu", "sample_ratio": 0}}`)))
	if err != nil {
		t.Fatal(err)
	}
	if r := c.Observability.Tracing.SampleRatio; r == nil || *r != 0 || c.Observability.Tracing.ServiceName != "gw-eu" {
		t.Fatalf("a ratio of zero is a real setting and must not become the default: %+v", c.Observability.Tracing)
	}
}

func TestObservabilityIsValidated(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"metrics without port":  {withObservability(`{"metrics_listen": "localhost"}`), "host:port"},
		"metrics on the api":    {strings.Replace(withObservability(`{"metrics_listen": "127.0.0.1:8080"}`), `"observability"`, `"listen": "127.0.0.1:8080", "observability"`, 1), "not for clients"},
		"endpoint not a url":    {withObservability(`{"tracing": {"otlp_endpoint": "tempo:4318"}}`), "http or https URL"},
		"endpoint missing":      {withObservability(`{"tracing": {}}`), "http or https URL"},
		"ratio above one":       {withObservability(`{"tracing": {"otlp_endpoint": "http://t:1", "sample_ratio": 1.5}}`), "between 0 and 1"},
		"ratio below zero":      {withObservability(`{"tracing": {"otlp_endpoint": "http://t:1", "sample_ratio": -0.1}}`), "between 0 and 1"},
		"unknown tracing field": {withObservability(`{"tracing": {"otlp_endpoint": "http://t:1", "grpc": true}}`), "unknown field"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.body)); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error = %v, want %q", err, tc.want)
			}
		})
	}
}
