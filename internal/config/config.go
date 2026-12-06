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
	Listen          string     `json:"listen"`
	MaxBodyBytes    int64      `json:"max_body_bytes"`
	ShutdownTimeout Duration   `json:"shutdown_timeout"`
	Routing         Routing    `json:"routing"`
	Providers       []Provider `json:"providers"`
	Models          []Model    `json:"models"`
	Teams           []Team     `json:"teams"`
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
}

// Team is a group of API keys that share an allow-list of models. An empty list allows every model.
type Team struct {
	Name   string   `json:"name"`
	Models []string `json:"models"`
	Keys   []Key    `json:"keys"`
}

// Key is one API key. Only its SHA-256 is stored, as lower-case hex, so the configuration file holds nothing a
// client can authenticate with. `llm-gateway keygen` prints a new key together with the hash to paste here.
type Key struct {
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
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
		seen := map[Target]bool{}
		for j, t := range m.Targets {
			tw := fmt.Sprintf("%s targets[%d]", where, j)
			if !providers[t.Provider] {
				bad("%s: provider %q is not defined", tw, t.Provider)
			}
			if t.Model == "" {
				bad("%s: model is required", tw)
			}
			if seen[t] {
				bad("%s: the same provider and model appear twice in one chain", tw)
			}
			seen[t] = true
		}
	}
	if len(c.Models) == 0 {
		bad("at least one model is required")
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
		if len(t.Keys) == 0 {
			bad("%s: at least one key is required", where)
		}
		for j, k := range t.Keys {
			kw := fmt.Sprintf("%s keys[%d]", where, j)
			if k.ID == "" {
				bad("%s: id is required", kw)
			}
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
