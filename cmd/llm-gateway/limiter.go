package main

import (
	"errors"
	"io"
	"log/slog"
	"time"

	"github.com/sungwoonpk/llm-gateway/internal/config"
	"github.com/sungwoonpk/llm-gateway/internal/limiter"
	"github.com/sungwoonpk/llm-gateway/internal/usage"
)

// buildLimiter makes the limiter the configuration asks for. Without a redis block the counters live in this process.
// With one they live in Redis, and the gateway starts even if Redis is down at that moment: what happens to requests
// then is the on_redis_error policy, not a reason to refuse to start. The returned closer releases the connections.
func buildLimiter(cfg *config.Config, getenv func(string) string, log *slog.Logger) (*limiter.Limiter, io.Closer, error) {
	l := cfg.Limiter
	if l.Redis == nil {
		return limiter.New(limiter.Options{Log: log}), nopCloser{}, nil
	}
	password, err := redisPassword(cfg, getenv)
	if err != nil {
		return nil, nil, err
	}
	store := limiter.NewRedis(limiter.RedisOptions{
		Addr: l.Redis.Addr, Password: password, DB: l.Redis.DB,
		KeyPrefix: l.Redis.KeyPrefix, Timeout: l.Redis.Timeout.Duration,
	})
	return limiter.New(limiter.Options{
		Store: store, Policy: limiter.Policy(l.OnRedisError), Cooldown: l.RetryRedisAfter.Duration, Log: log,
	}), store, nil
}

// redisPassword reads the Redis password from the environment variable the configuration names, if it names one.
func redisPassword(cfg *config.Config, getenv func(string) string) (string, error) {
	env := cfg.Limiter.Redis.PasswordEnv
	if env == "" {
		return "", nil
	}
	if password := getenv(env); password != "" {
		return password, nil
	}
	return "", errors.New("limiter: the environment variable " + env + " is not set")
}

// buildUsage makes the ledger of what each key used. It is kept where the limiter's counters are: in this process, or
// in the same Redis, so that a report from any instance covers all of them. In Redis the totals are written once a
// second, off the request path. The returned closer releases the connections.
func buildUsage(cfg *config.Config, getenv func(string) string, log *slog.Logger) (*usage.Ledger, io.Closer, error) {
	l := cfg.Limiter
	if l.Redis == nil {
		return usage.New(usage.NewMemory(nil), usage.Options{Log: log}), nopCloser{}, nil
	}
	password, err := redisPassword(cfg, getenv)
	if err != nil {
		return nil, nil, err
	}
	store := usage.NewRedis(usage.RedisOptions{
		Addr: l.Redis.Addr, Password: password, DB: l.Redis.DB, KeyPrefix: l.Redis.KeyPrefix, Timeout: l.Redis.Timeout.Duration,
	})
	return usage.New(store, usage.Options{FlushEvery: time.Second, Log: log}), store, nil
}

type nopCloser struct{}

func (nopCloser) Close() error { return nil }

// limiterMode says in a word where the counters are kept, for the start-up log.
func limiterMode(cfg *config.Config) string {
	if cfg.Limiter.Redis == nil {
		return "memory"
	}
	return "redis"
}
