# Roadmap

| # | Milestone | Status |
|---|---|---|
| 1 | Core proxy: OpenAI-compatible API with streaming, a mock provider with fault injection, teams and keys, an adapter that also covers Ollama, CI | done |
| 2 | Fallback routing: a provider chain per model alias, retries with backoff and jitter, circuit breaker, an Anthropic adapter with format translation, the streaming rule (fall back only before the first chunk) | next |
| 3 | Rate limits and budgets: Redis token bucket (requests and tokens per minute), reserve an estimate then settle on the real count, per-team dollar budgets, a policy for when Redis is down, a two-instance test | |
| 4 | Observability: OpenTelemetry traces, Prometheus metrics, a Grafana dashboard provisioned from files, one docker compose for the whole stack | |
| 5 | Demo and measurements: one command that sends load, kills a provider and shows the success rate holding on the dashboard; the gateway's own overhead measured at p50 and p99 | |

## What milestone 1 does not have

- One provider per model alias, so a provider outage is an error for the client, not a fallback. The demo shows this honestly.
- No retries, no rate limits, no budgets, no metrics endpoint. The access log carries the numbers they will need (tokens, time to first token, outcome).
- Keys and configuration are read once at start-up.
- Plain HTTP only. Put a proxy in front for TLS.

## Not verified against real services

Nothing here has run against OpenAI, Anthropic or a real Ollama server. Everything is tested against the mock. See [decision 0003](decisions/0003-mock-first-no-paid-services.md). An optional manual check against a local Ollama, which is free, is possible once it is installed: add a provider with `base_url` `http://127.0.0.1:11434/v1` and a model alias for a model that has been pulled.
