# Roadmap

| # | Milestone | Status |
|---|---|---|
| 1 | Core proxy: OpenAI-compatible API with streaming, a mock provider with fault injection, teams and keys, an adapter that also covers Ollama, CI | done |
| 2 | Fallback routing: a provider chain per model alias, retries with backoff and jitter, circuit breaker, retry budget, an Anthropic adapter with format translation, the streaming rule (fall back only before the first chunk) | done |
| 3 | Rate limits and budgets: token buckets for requests and tokens per minute, reserve an estimate then settle on the real count, per-team dollar budgets, a memory store and a Redis store, a policy for when Redis is down, two instances sharing a limit | done |
| 4 | Observability: OpenTelemetry traces, Prometheus metrics, a Grafana dashboard provisioned from files, one docker compose for the whole stack | done |
| 5 | Demo and measurements: one command that sends load, kills a provider and shows the success rate holding on the dashboard; the gateway's own overhead measured at p50 and p99 | done |

## What is not there yet

- The limits are per team, not per key, and they are read once at start-up like the rest of the configuration. There is no endpoint that reports a team's usage: the response headers and the access log are what there is.
- Spend is counted from the prices written in the configuration, not from a provider's invoice, and it is not kept anywhere but the limiter's counters: a restart of an in-memory limiter forgets it.
- No alert rules and no recording rules: the dashboard is for looking, and nothing pages anyone. Traces are not sampled by anything smarter than a ratio (no keeping all failed requests).
- The Anthropic adapter does not translate tool calls, JSON mode or several choices. Those requests are served by an OpenAI-protocol provider in the chain, or answered with a 400 when none can. See [anthropic-translation.md](anthropic-translation.md).
- The circuit breaker counts failures in a row, not a rate over a window, and the retry budget is kept per process. The limits, by contrast, can be shared between instances through Redis.
- A provider that hangs instead of failing costs the requests that are already waiting for it a whole `request_timeout`, even with `slow_after` set, which only stops later requests from joining them ([performance.md](performance.md#when-the-provider-hangs-instead-of-failing)). Starting the next provider in parallel when a call turns slow (hedging) would cut that, at the price of paying for two calls; it is not built.
- Keys and configuration are read once at start-up.
- Plain HTTP only. Put a proxy in front for TLS.

## Not verified against real services

The overhead figures in [performance.md](performance.md) are from one laptop with the load generator, the gateway and the mocks sharing it, over loopback, with the in-memory limit store. `scripts/check-failover.sh` runs against the compose stack only in CI, where it passes; it was also rehearsed here against real gateway and mock processes and a stand-in for Prometheus and Grafana.

Nothing here has run against OpenAI, Anthropic or a real Ollama server, nor with a Collector, Jaeger or a hosted trace backend (only Tempo, see [observability.md](observability.md#not-verified)), and the Redis store has only run against a single plain Redis 7, never a managed one, a cluster or TLS, see [limits.md](limits.md#not-verified). Everything is tested against the mock, which for the Anthropic protocol is deliberately strict. See [decision 0003](decisions/0003-mock-first-no-paid-services.md) and [decision 0010](decisions/0010-anthropic-translation-scope.md). An optional manual check against a local Ollama, which is free, is possible once it is installed: add a provider with `base_url` `http://127.0.0.1:11434/v1` and a model alias for a model that has been pulled.
