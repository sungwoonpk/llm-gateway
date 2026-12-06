package main

import (
	"errors"
	"io"
	"log/slog"

	"github.com/sungwoonpk/llm-gateway/internal/config"
	"github.com/sungwoonpk/llm-gateway/internal/limiter"
)

// buildLimiter makes the limiter the configuration asks for. Without a redis block the counters live in this process.
// With one they live in Redis, and the gateway starts even if Redis is down at that moment: what happens to requests
// then is the on_redis_error policy, not a reason to refuse to start. The returned closer releases the connections.
func buildLimiter(cfg *config.Config, getenv func(string) string, log *slog.Logger) (*limiter.Limiter, io.Closer, error) {
	l := cfg.Limiter
	if l.Redis == nil {
		return limiter.New(limiter.Options{Log: log}), nopCloser{}, nil
	}
	var password string
	if env := l.Redis.PasswordEnv; env != "" {
		if password = getenv(env); password == "" {
			return nil, nil, errors.New("limiter: the environment variable " + env + " is not set")
		}
	}
	store := limiter.NewRedis(limiter.RedisOptions{
		Addr: l.Redis.Addr, Password: password, DB: l.Redis.DB,
		KeyPrefix: l.Redis.KeyPrefix, Timeout: l.Redis.Timeout.Duration,
	})
	return limiter.New(limiter.Options{
		Store: store, Policy: limiter.Policy(l.OnRedisError), Cooldown: l.RetryRedisAfter.Duration, Log: log,
	}), store, nil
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
