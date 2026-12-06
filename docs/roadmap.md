# Roadmap

| # | Milestone | Status |
|---|---|---|
| 1 | Core proxy: OpenAI-compatible API with streaming, a mock provider with fault injection, teams and keys, an adapter that also covers Ollama, CI | done |
| 2 | Fallback routing: a provider chain per model alias, retries with backoff and jitter, circuit breaker, retry budget, an Anthropic adapter with format translation, the streaming rule (fall back only before the first chunk) | done |
| 3 | Rate limits and budgets: Redis token bucket (requests and tokens per minute), reserve an estimate then settle on the real count, per-team dollar budgets, a policy for when Redis is down, a two-instance test | next |
| 4 | Observability: OpenTelemetry traces, Prometheus metrics, a Grafana dashboard provisioned from files, one docker compose for the whole stack | |
| 5 | Demo and measurements: one command that sends load, kills a provider and shows the success rate holding on the dashboard; the gateway's own overhead measured at p50 and p99 | |

## What is not there yet

- No rate limits and no budgets (milestone 3). The access log carries the numbers they will need (tokens, time to first token, outcome).
- No metrics endpoint or traces (milestone 4). The access log and the breaker log lines are what there is.
- The Anthropic adapter does not translate tool calls, JSON mode or several choices. Those requests are served by an OpenAI-protocol provider in the chain, or answered with a 400 when none can. See [anthropic-translation.md](anthropic-translation.md).
- The circuit breaker counts failures in a row, not a rate over a window, and the retry budget is kept per process.
- Keys and configuration are read once at start-up.
- Plain HTTP only. Put a proxy in front for TLS.

## Not verified against real services

Nothing here has run against OpenAI, Anthropic or a real Ollama server. Everything is tested against the mock, which for the Anthropic protocol is deliberately strict. See [decision 0003](decisions/0003-mock-first-no-paid-services.md) and [decision 0010](decisions/0010-anthropic-translation-scope.md). An optional manual check against a local Ollama, which is free, is possible once it is installed: add a provider with `base_url` `http://127.0.0.1:11434/v1` and a model alias for a model that has been pulled.
