# 0014. Prometheus metrics on their own listener, with labels that clients cannot grow

## Decision

The gateway serves Prometheus metrics at `GET /metrics` on a separate listener (`observability.metrics_listen`), off unless configured. It uses `github.com/prometheus/client_golang`, in a registry of its own. Every label takes its values from the configuration (team, model alias, provider) or from a short fixed list (outcome, status code, token direction, limit reason). A value that a client wrote is never a label.

## Why

- The page names teams, models and providers, and says how much each team spends. That is for operators, not for the clients of the API, so it is on another port, which can be left off the public network. The configuration refuses to put the two on the same address.
- A label whose value comes from a request is a way for any caller to create series without limit until Prometheus runs out of memory. So the model label is the alias the request resolved to, and a request for a model that does not exist counts under `none`; a request with a key nobody has counts under the team `none`. The tests send twenty made-up model names and check that none reaches the page.
- A registry of its own means nothing else in the process can add series to the page, and a test checks that the page holds only `llm_gateway_*`, `go_*` and `process_*`.
- The names follow the Prometheus conventions (`_total` for counters, base units, `_seconds`), checked with the library's linter in a test.
- The client library is the standard one, and writing the text format, the histograms and the concurrency by hand would be code that every metric depends on.

## What is measured

| Metric | Shows |
|---|---|
| `requests_total{team,model,provider,status,outcome}` | Rate and success, per team and provider |
| `request_duration_seconds{model,outcome}` | End-to-end latency, streams included |
| `time_to_first_token_seconds{model,provider}` | How soon a stream starts |
| `tokens_total{team,model,provider,direction}`, `cost_usd_total{...}` | Usage and spend |
| `fallbacks_total{model,provider}` | How often the first provider was not the one that answered |
| `upstream_attempts_total{provider,outcome}`, `upstream_attempt_duration_seconds{provider}` | Every try, retries and skipped providers included |
| `circuit_breaker_state{provider}`, `circuit_breaker_transitions_total{provider,to}` | Breakers |
| `limited_total{team,key,reason}`, `limiter_degraded` | Limits and the state of the limit store |
| `config_reloads_total{result}` | Attempts to reload the configuration, by how they ended: `ok`, `invalid`, `needs_restart`, `failed`. The label is a fixed list |
| `inflight_requests` | Load |

A test checks that every query of the provisioned dashboard uses a metric and labels that exist, and that every metric has a panel.

## Costs

- The number of series is teams x models x providers x statuses x outcomes at worst, which is small for a gateway with a handful of each, and large for one with thousands of teams. A deployment like that would drop the team label.
- The latency histogram has fixed buckets, from 10 ms to 60 s. A quantile read from it is only as exact as the bucket it falls in.
- Cost is counted from the prices in the configuration, and is zero for a target without a price.

## Alternatives

- OpenTelemetry metrics with a Prometheus exporter: one SDK for everything, and more moving parts than a counter and a histogram need.
- The metrics on the API port, behind the team keys: simpler to run, and it makes the page reachable by whoever can reach the API.
- A hand-written text format: no dependency, and every histogram a place for a bug.
