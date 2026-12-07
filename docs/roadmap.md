# Roadmap

| # | Milestone | Status |
|---|---|---|
| 1 | Core proxy: OpenAI-compatible API with streaming, a mock provider with fault injection, teams and keys, an adapter that also covers Ollama, CI | done |
| 2 | Fallback routing: a provider chain per model alias, retries with backoff and jitter, circuit breaker, retry budget, an Anthropic adapter with format translation, the streaming rule (fall back only before the first chunk) | done |
| 3 | Rate limits and budgets: token buckets for requests and tokens per minute, reserve an estimate then settle on the real count, per-team dollar budgets, a memory store and a Redis store, a policy for when Redis is down, two instances sharing a limit | done |
| 4 | Observability: OpenTelemetry traces, Prometheus metrics, a Grafana dashboard provisioned from files, one docker compose for the whole stack | done |
| 5 | Demo and measurements: one command that sends load, kills a provider and shows the success rate holding on the dashboard; the gateway's own overhead measured at p50 and p99 | done |
| after 5 | Slow-call handling (`slow_after`) and hedged calls (`hedge`); limits per key; a usage ledger with a report for each key and for the operator; reloading teams and models on SIGHUP; tool calls through the Anthropic adapter; usage by model and `llm-gateway usage`, a table of the operator's report | done |

## What is not there yet

- A key's limits are a second set of counters next to its team's, not a share of the team's: a team's total is not divided among its keys.
- Spend is counted from the prices written in the configuration, not from a provider's invoice. The usage ledger keeps it per key and day for 62 days (in Redis when the limiter is, otherwise in memory and gone at a restart), by model alias too, with no breakdown by provider and nothing finer than a day. See [usage.md](usage.md#not-verified).
- No alert rules and no recording rules: the dashboard is for looking, and nothing pages anyone. Traces are not sampled by anything smarter than a ratio (no keeping all failed requests).
- The Anthropic adapter does not translate JSON mode, several choices or the legacy `functions` (tool calls are translated, see [decision 0019](decisions/0019-tool-calls-through-the-anthropic-adapter.md)). Those requests are served by an OpenAI-protocol provider in the chain, or answered with a 400 when none can. See [anthropic-translation.md](anthropic-translation.md).
- The circuit breaker counts failures in a row, not a rate over a window, and the retry budget is kept per process. The limits, by contrast, can be shared between instances through Redis.
- A provider that hangs instead of failing costs the requests that are already waiting for it a whole `request_timeout` unless `hedge` is on ([performance.md](performance.md#when-the-provider-hangs-instead-of-failing)). Hedging goes to the next provider in the chain only, and its budget rule is a plain share of traffic: nothing adapts to how slow the provider usually is, so `slow_after` has to be picked by hand.
- Only teams and models are reloaded (SIGHUP). Providers, routing, the limiter and observability are read at start-up, and a file that changes them is refused whole. Nothing watches the file: someone has to send the signal, and a deployment that writes the file on a schedule has to do that too. See [configuration.md](configuration.md#changing-the-file-while-the-gateway-runs).
- Plain HTTP only. Put a proxy in front for TLS.

## Not verified against real services

The overhead figures in [performance.md](performance.md) are from one laptop with the load generator, the gateway and the mocks sharing it, over loopback, with the in-memory limit store. `scripts/check-failover.sh` runs against the compose stack only in CI, where it passes; it was also rehearsed here against real gateway and mock processes and a stand-in for Prometheus and Grafana.

Reloading was exercised with real processes and a real SIGHUP against the mock, in CI and by hand, but never with a deployment's own tooling (a service manager, a Kubernetes sidecar writing the file), and not with a Redis-backed limiter under a reload that changes limits while other instances still run the old file: each instance applies its own file, and nothing checks that they agree.

Nothing here has run against OpenAI, Anthropic or a real Ollama server, nor with a Collector, Jaeger or a hosted trace backend (only Tempo, see [observability.md](observability.md#not-verified)), and the Redis store has only run against a single plain Redis 7, never a managed one, a cluster or TLS, see [limits.md](limits.md#not-verified). Everything is tested against the mock, which for the Anthropic protocol is deliberately strict. See [decision 0003](decisions/0003-mock-first-no-paid-services.md) and [decision 0010](decisions/0010-anthropic-translation-scope.md). An optional manual check against a local Ollama, which is free, is possible once it is installed: add a provider with `base_url` `http://127.0.0.1:11434/v1` and a model alias for a model that has been pulled.
