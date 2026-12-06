// Package config loads and validates the gateway's JSON configuration. Validation collects every problem it finds,
// so a broken file is fixed in one pass instead of one error at a time.
package config

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"time"
)

// Duration is a time.Duration written as a string such as "30s" in the file.
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return errors.New(`a duration must be a string such as "30s"`)
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	if v <= 0 {
		return errors.New("a duration must be positive")
	}
	d.Duration = v
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

// Config is the whole configuration file.
type Config struct {
	Listen          string        `json:"listen"`
	MaxBodyBytes    int64         `json:"max_body_bytes"`
	ShutdownTimeout Duration      `json:"shutdown_timeout"`
	Routing         Routing       `json:"routing"`
	Limiter         Limiter       `json:"limiter"`
	Observability   Observability `json:"observability"`
	Providers       []Provider    `json:"providers"`
	Models          []Model       `json:"models"`
	Teams           []Team        `json:"teams"`
}

// Routing is how hard the gateway tries before it gives up on a request. Every field has a default.
type Routing struct {
	// MaxAttemptsPerTarget counts the first try, so 2 is one retry on the same provider.
	MaxAttemptsPerTarget int `json:"max_attempts_per_target"`
	// MaxTotalAttempts caps the tries of one request across its whole provider chain.
	MaxTotalAttempts int      `json:"max_total_attempts"`
	BackoffInitial   Duration `json:"backoff_initial"`
	BackoffMax       Duration `json:"backoff_max"`
	// BreakerFailures is how many failures in a row open a provider's circuit breaker.
	BreakerFailures int      `json:"breaker_failures"`
	BreakerOpenFor  Duration `json:"breaker_open_for"`
	// RetryBudgetRatio is how many retries each request to a provider earns. A pointer, because zero is a real setting
	// (retries only from the starting allowance) and must be told apart from "not set".
	RetryBudgetRatio *float64 `json:"retry_budget_ratio"`
	RetryBudgetMax   float64  `json:"retry_budget_max"`
}

// Observability is what the gateway reports about itself. Both parts are off unless configured.
type Observability struct {
	// MetricsListen is an address such as "127.0.0.1:9464" on which GET /metrics serves Prometheus metrics. It is a
	// separate listener from the API on purpose: the page names teams and models, and is not for clients.
	MetricsListen string   `json:"metrics_listen"`
	Tracing       *Tracing `json:"tracing"`
}

// Tracing sends OpenTelemetry spans to an OTLP/HTTP receiver.
type Tracing struct {
	// OTLPEndpoint is the base URL of the receiver, such as "http://tempo:4318". Spans are posted to its /v1/traces.
	OTLPEndpoint string `json:"otlp_endpoint"`
	ServiceName  string `json:"service_name"`
	// SampleRatio is the share of new traces kept, between 0 and 1. A pointer, because 0 is a real setting. A request
	// that arrives with a trace its caller has already decided on follows the caller.
	SampleRatio *float64 `json:"sample_ratio"`
}

// Limiter is how the per-team limits are kept. Without a redis block the counters live in this process, which is right
// for one instance. With one they are shared by every instance that uses the same Redis.
type Limiter struct {
	Redis *Redis `json:"redis"`
	// OnRedisError is what to do with a request while Redis cannot be reached: "local" keeps limiting with a counter
	// in this process, "allow" lets everything through, "deny" refuses everything.
	OnRedisError string `json:"on_redis_error"`
	// RetryRedisAfter is how long a failed Redis is left alone before one request tries it again.
	RetryRedisAfter Duration `json:"retry_redis_after"`
	// DefaultMaxOutputTokens is the answer length assumed for a request that sets no limit of its own, when estimating
	// what to reserve.
	DefaultMaxOutputTokens int `json:"default_max_output_tokens"`
}

// Redis is where the shared counters are kept.
type Redis struct {
	Addr string `json:"addr"`
	// PasswordEnv names the environment variable that holds the password, so that it is not in this file.
	PasswordEnv string `json:"password_env"`
	DB          int    `json:"db"`
	KeyPrefix   string `json:"key_prefix"`
	// Timeout bounds the connection and every command, and so the most a request waits for a dead Redis.
	Timeout Duration `json:"timeout"`
}

// Provider is one upstream. Type "openai" speaks the OpenAI chat-completions protocol, which also covers Ollama and
// every other server that copies it. Type "anthropic" speaks the Anthropic Messages API and is translated to and from
// the OpenAI protocol.
type Provider struct {
	Name              string   `json:"name"`
	Type              string   `json:"type"`
	BaseURL           string   `json:"base_url"`
	APIKeyEnv         string   `json:"api_key_env"`
	RequestTimeout    Duration `json:"request_timeout"`
	StreamIdleTimeout Duration `json:"stream_idle_timeout"`
	// SlowAfter, when above zero, makes the circuit breaker count a call as a failure as soon as it has been waiting
	// that long for an answer (for a stream, for its first chunk), without waiting for it to end. The call itself is
	// left running. It is off by default because only the operator knows how long this provider normally takes.
	SlowAfter Duration `json:"slow_after"`
	// Hedge, which needs SlowAfter, makes a call that turns slow also start a call to the next provider in the chain,
	// without cancelling it. The first to answer is used and the other is cancelled. It costs a second call, so it is
	// off by default.
	Hedge bool `json:"hedge"`
	// DefaultMaxTokens is used for type "anthropic" when the client sets no limit, because that API requires one.
	DefaultMaxTokens int `json:"default_max_tokens"`
}

// Model maps the name clients use to a chain of providers, tried in order.
type Model struct {
	Alias   string   `json:"alias"`
	Targets []Target `json:"targets"`
}

// Target is one provider in a chain, and the name that provider knows the model by.
type Target struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	// Price is what this provider charges for this model. It is needed for a team that has a dollar budget.
	Price *Price `json:"price"`
}

// Price is in US dollars per million tokens.
type Price struct {
	InputPerMillion  float64 `json:"input_per_million_usd"`
	OutputPerMillion float64 `json:"output_per_million_usd"`
}

// Team is a group of API keys that share an allow-list of models. An empty list allows every model.
type Team struct {
	Name   string   `json:"name"`
	Models []string `json:"models"`
	Keys   []Key    `json:"keys"`
	Limits *Limits  `json:"limits"`
}

// Limits is what a team, or one key of a team, may use. Every field is optional and zero means no limit of that
// kind. A key's limits come on top of its team's: a request has to fit in both.
type Limits struct {
	RequestsPerMinute int64 `json:"requests_per_minute"`
	TokensPerMinute   int64 `json:"tokens_per_minute"`
	// BudgetUSD is how many dollars the team may spend in one period, counted from the prices of the targets.
	BudgetUSD float64 `json:"budget_usd"`
	// BudgetPeriod is "day" (the default) or "month", both in UTC.
	BudgetPeriod string `json:"budget_period"`
}

// Key is one API key. Only its SHA-256 is stored, as lower-case hex, so the configuration file holds nothing a
// client can authenticate with. `llm-gateway keygen` prints a new key together with the hash to paste here.
type Key struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
	// Limits are this key's own, counted separately from the team's total. They bound one key (a service, a person)
	// inside a team whose total is shared by all its keys.
	Limits *Limits `json:"limits"`
}

const (
	defaultListen               = "127.0.0.1:8080"
	defaultMaxBody              = 4 << 20
	defaultShutdown             = 20 * time.Second
	defaultRequestTimeout       = 60 * time.Second
	defaultStreamIdle           = 30 * time.Second
	ProviderTypeOpenAI          = "openai"
	ProviderTypeAnthropic       = "anthropic"
	maxConfigBytes              = 1 << 20
	sha256HexLength             = 64
	minimumBodyLimit      int64 = 1024
)

// Load reads and validates the file at path.
func Load(path string) (*Config, error) {
	f, err := os.Open(path) // #nosec G304 -- the operator chooses the configuration path
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }() // only read from
	data, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxConfigBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxConfigBytes)
	}
	c, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return c, nil
}

// Parse decodes, fills in defaults and validates. Unknown fields are errors: a misspelt setting that is silently
// ignored is worse than a refusal to start.
func Parse(data []byte) (*Config, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("unexpected data after the configuration object")
	}
	c.applyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) applyDefaults() {
	if c.Listen == "" {
		c.Listen = defaultListen
	}
	if c.MaxBodyBytes == 0 {
		c.MaxBodyBytes = defaultMaxBody
	}
	if c.ShutdownTimeout.Duration == 0 {
		c.ShutdownTimeout.Duration = defaultShutdown
	}
	r := &c.Routing
	if r.MaxAttemptsPerTarget == 0 {
		r.MaxAttemptsPerTarget = 2
	}
	if r.MaxTotalAttempts == 0 {
		r.MaxTotalAttempts = 4
	}
	if r.BackoffInitial.Duration == 0 {
		r.BackoffInitial.Duration = 100 * time.Millisecond
	}
	if r.BackoffMax.Duration == 0 {
		r.BackoffMax.Duration = 2 * time.Second
	}
	if r.BreakerFailures == 0 {
		r.BreakerFailures = 5
	}
	if r.BreakerOpenFor.Duration == 0 {
		r.BreakerOpenFor.Duration = 30 * time.Second
	}
	if r.RetryBudgetRatio == nil {
		ratio := 0.1
		r.RetryBudgetRatio = &ratio
	}
	if r.RetryBudgetMax == 0 {
		r.RetryBudgetMax = 10
	}
	l := &c.Limiter
	if l.OnRedisError == "" {
		l.OnRedisError = "local"
	}
	if l.RetryRedisAfter.Duration == 0 {
		l.RetryRedisAfter.Duration = 2 * time.Second
	}
	if l.DefaultMaxOutputTokens == 0 {
		l.DefaultMaxOutputTokens = 1024
	}
	if rd := l.Redis; rd != nil {
		if rd.KeyPrefix == "" {
			rd.KeyPrefix = "llm-gateway"
		}
		if rd.Timeout.Duration == 0 {
			rd.Timeout.Duration = 50 * time.Millisecond
		}
	}
	if t := c.Observability.Tracing; t != nil {
		if t.ServiceName == "" {
			t.ServiceName = "llm-gateway"
		}
		if t.SampleRatio == nil {
			one := 1.0
			t.SampleRatio = &one
		}
	}
	for i := range c.Teams {
		t := &c.Teams[i]
		t.Limits.defaultPeriod()
		for j := range t.Keys {
			t.Keys[j].Limits.defaultPeriod()
		}
	}
	for i := range c.Providers {
		p := &c.Providers[i]
		if p.Type == "" {
			p.Type = ProviderTypeOpenAI
		}
		if p.RequestTimeout.Duration == 0 {
			p.RequestTimeout.Duration = defaultRequestTimeout
		}
		if p.StreamIdleTimeout.Duration == 0 {
			p.StreamIdleTimeout.Duration = defaultStreamIdle
		}
		p.BaseURL = strings.TrimRight(p.BaseURL, "/")
	}
}

func (l *Limits) defaultPeriod() {
	if l != nil && l.BudgetUSD > 0 && l.BudgetPeriod == "" {
		l.BudgetPeriod = "day"
	}
}

// Validate reports every problem at once.
func (c *Config) Validate() error {
	var errs []error
	bad := func(format string, args ...any) { errs = append(errs, fmt.Errorf(format, args...)) }

	if c.MaxBodyBytes < minimumBodyLimit {
		bad("max_body_bytes must be at least %d", minimumBodyLimit)
	}

	providers := map[string]bool{}
	for i, p := range c.Providers {
		where := fmt.Sprintf("providers[%d]", i)
		switch {
		case p.Name == "":
			bad("%s: name is required", where)
		case providers[p.Name]:
			bad("%s: provider %q is defined twice", where, p.Name)
		default:
			providers[p.Name] = true
			where = fmt.Sprintf("provider %q", p.Name)
		}
		if p.Type != ProviderTypeOpenAI && p.Type != ProviderTypeAnthropic {
			bad("%s: unknown type %q (supported: %q, %q)", where, p.Type, ProviderTypeOpenAI, ProviderTypeAnthropic)
		}
		if p.SlowAfter.Duration >= p.RequestTimeout.Duration && p.SlowAfter.Duration > 0 {
			bad("%s: slow_after must be shorter than request_timeout (%s), or left out", where, p.RequestTimeout.Duration)
		}
		if p.Hedge && p.SlowAfter.Duration == 0 {
			bad("%s: hedge needs slow_after, which says when a call counts as slow", where)
		}
		if p.DefaultMaxTokens < 0 || (p.DefaultMaxTokens > 0 && p.Type != ProviderTypeAnthropic) {
			bad("%s: default_max_tokens must not be negative, and only applies to type %q", where, ProviderTypeAnthropic)
		}
		u, err := url.Parse(p.BaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			bad("%s: base_url %q must be an http or https URL", where, p.BaseURL)
		}
	}
	if len(c.Providers) == 0 {
		bad("at least one provider is required")
	}

	r := c.Routing
	switch {
	case r.MaxAttemptsPerTarget < 1:
		bad("routing: max_attempts_per_target must be at least 1")
	case r.MaxTotalAttempts < 1:
		bad("routing: max_total_attempts must be at least 1")
	case r.BreakerFailures < 1:
		bad("routing: breaker_failures must be at least 1")
	case r.BackoffInitial.Duration > r.BackoffMax.Duration:
		bad("routing: backoff_initial must not be longer than backoff_max")
	case r.RetryBudgetRatio != nil && (*r.RetryBudgetRatio < 0 || *r.RetryBudgetRatio > 1):
		bad("routing: retry_budget_ratio must be between 0 and 1")
	case r.RetryBudgetMax < 1:
		bad("routing: retry_budget_max must be at least 1")
	}

	aliases := map[string]bool{}
	for i, m := range c.Models {
		where := fmt.Sprintf("models[%d]", i)
		switch {
		case m.Alias == "":
			bad("%s: alias is required", where)
		case aliases[m.Alias]:
			bad("%s: model alias %q is defined twice", where, m.Alias)
		default:
			aliases[m.Alias] = true
			where = fmt.Sprintf("model %q", m.Alias)
		}
		if len(m.Targets) == 0 {
			bad("%s: at least one target is required", where)
		}
		type pm struct{ provider, model string }
		seen := map[pm]bool{}
		for j, t := range m.Targets {
			tw := fmt.Sprintf("%s targets[%d]", where, j)
			if !providers[t.Provider] {
				bad("%s: provider %q is not defined", tw, t.Provider)
			}
			if t.Model == "" {
				bad("%s: model is required", tw)
			}
			if seen[pm{t.Provider, t.Model}] {
				bad("%s: the same provider and model appear twice in one chain", tw)
			}
			seen[pm{t.Provider, t.Model}] = true
			if p := t.Price; p != nil && (p.InputPerMillion < 0 || p.OutputPerMillion < 0) {
				bad("%s: prices must not be negative", tw)
			}
		}
	}
	if len(c.Models) == 0 {
		bad("at least one model is required")
	}

	lm := c.Limiter
	switch lm.OnRedisError {
	case "local", "allow", "deny":
	default:
		bad(`limiter: on_redis_error must be "local", "allow" or "deny"`)
	}
	if lm.DefaultMaxOutputTokens < 1 {
		bad("limiter: default_max_output_tokens must be at least 1")
	}
	if rd := lm.Redis; rd != nil {
		if h, port, err := net.SplitHostPort(rd.Addr); err != nil || h == "" || port == "" {
			bad(`limiter: redis addr %q must be host:port`, rd.Addr)
		}
		if rd.DB < 0 {
			bad("limiter: redis db must not be negative")
		}
	}

	if ml := c.Observability.MetricsListen; ml != "" {
		if h, port, err := net.SplitHostPort(ml); err != nil || h == "" || port == "" {
			bad("observability: metrics_listen %q must be host:port", ml)
		} else if ml == c.Listen && port != "0" {
			bad("observability: metrics_listen must not be the same address as listen: the metrics page is not for clients")
		}
	}
	if t := c.Observability.Tracing; t != nil {
		if u, err := url.Parse(t.OTLPEndpoint); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			bad("observability: tracing otlp_endpoint %q must be an http or https URL", t.OTLPEndpoint)
		}
		if t.SampleRatio != nil && (*t.SampleRatio < 0 || *t.SampleRatio > 1) {
			bad("observability: tracing sample_ratio must be between 0 and 1")
		}
	}

	teams := map[string]bool{}
	hashes := map[string]string{}
	for i, t := range c.Teams {
		where := fmt.Sprintf("teams[%d]", i)
		switch {
		case t.Name == "":
			bad("%s: name is required", where)
		case teams[t.Name]:
			bad("%s: team %q is defined twice", where, t.Name)
		default:
			teams[t.Name] = true
			where = fmt.Sprintf("team %q", t.Name)
		}
		for _, a := range t.Models {
			if !aliases[a] {
				bad("%s: model %q is not defined", where, a)
			}
		}
		c.validateLimits(where, t.Models, t.Limits, bad)
		if len(t.Keys) == 0 {
			bad("%s: at least one key is required", where)
		}
		ids := map[string]bool{}
		for j, k := range t.Keys {
			kw := fmt.Sprintf("%s keys[%d]", where, j)
			switch {
			case k.ID == "":
				bad("%s: id is required", kw)
			case ids[k.ID]:
				bad("%s: key id %q is used twice in this team, and limits and usage are kept by id", kw, k.ID)
			default:
				ids[k.ID] = true
				kw = fmt.Sprintf("%s key %q", where, k.ID)
			}
			c.validateLimits(kw, t.Models, k.Limits, bad)
			if b, err := hex.DecodeString(k.SHA256); err != nil || len(k.SHA256) != sha256HexLength || len(b) != 32 || k.SHA256 != strings.ToLower(k.SHA256) {
				bad("%s: sha256 must be 64 lower-case hex characters", kw)
				continue
			}
			if other, dup := hashes[k.SHA256]; dup {
				bad("%s: the same key already belongs to %s", kw, other)
			}
			hashes[k.SHA256] = where
		}
	}
	if len(c.Teams) == 0 {
		bad("at least one team is required")
	}
	return errors.Join(errs...)
}

// validateLimits checks the limits of a team or of one of its keys, and that a dollar budget can be counted: every
// target that can be reached with the allow-list models (empty means every model) must have a price, because a
// request is charged by the target that answered it.
func (c *Config) validateLimits(where string, models []string, l *Limits, bad func(string, ...any)) {
	if l == nil {
		return
	}
	if l.RequestsPerMinute < 0 || l.TokensPerMinute < 0 || l.BudgetUSD < 0 {
		bad("%s: limits must not be negative", where)
	}
	if l.BudgetPeriod != "" && l.BudgetPeriod != "day" && l.BudgetPeriod != "month" {
		bad(`%s: budget_period must be "day" or "month"`, where)
	}
	if l.BudgetPeriod != "" && l.BudgetUSD == 0 {
		bad("%s: budget_period is set but budget_usd is not", where)
	}
	if l.BudgetUSD == 0 {
		return
	}
	allowed := map[string]bool{}
	for _, a := range models {
		allowed[a] = true
	}
	for _, m := range c.Models {
		if len(allowed) > 0 && !allowed[m.Alias] {
			continue
		}
		for _, tg := range m.Targets {
			if tg.Price == nil {
				bad("%s has a budget, so model %q target %s/%s needs a price", where, m.Alias, tg.Provider, tg.Model)
			}
		}
	}
}
