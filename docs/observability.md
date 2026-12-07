# Observability

Three things tell you what the gateway is doing: the access log (one JSON line per request, see [architecture.md](architecture.md#access-log)), Prometheus metrics, and OpenTelemetry traces. The metrics and the traces are off until the configuration turns them on.

```json
"observability": {
  "metrics_listen": "127.0.0.1:9464",
  "tracing": { "otlp_endpoint": "http://127.0.0.1:4318", "service_name": "llm-gateway", "sample_ratio": 1 }
}
```

## The whole stack in one command

```
make stack-up      # the gateway, two mock providers, Redis, Prometheus, Tempo and Grafana
make traffic       # a minute of mixed requests
open http://127.0.0.1:3000
```

Grafana opens on the dashboard "LLM Gateway", provisioned from `examples/compose/grafana`. Nothing is clicked or imported. The admin login is admin / admin and anyone on the machine may look. Everything is published on 127.0.0.1 only. `make stack-down` removes it.

To see something happen, take the first provider down and watch the dashboard (answers move to the second provider, the breaker opens, fallbacks rise), then bring it back:

```
curl -X PUT 127.0.0.1:9001/__mock/faults -d '{"error_rate":1,"error_status":503}'
curl -X PUT 127.0.0.1:9001/__mock/faults -d '{}'
```

To do the same under load, with the success rate and the latency measured from the outside, run `make failover` (it sends 20 requests a second for 90 seconds, takes the first provider down for the middle third and brings it back) and keep the dashboard open: "Answered successfully" stays near 100%, "Answers by provider" moves to the second provider, "Circuit breaker state" opens and closes. The same run is a check in CI, see [performance.md](performance.md).

Every request has an `X-Trace-Id` response header. Paste it into Grafana, in Explore with the Tempo datasource, to see the trace of that request.

The keys of the demo are `lgw-compose-demo-key` (team search, 6000 requests a minute) and `lgw-compose-interns-key` (team interns, 20 requests a minute and a budget of five cents a day, so it hits both limits). They are published here and in the script, so they are not secrets, and the stack listens on 127.0.0.1 only.

## Metrics

`GET /metrics` on `metrics_listen`, a listener of its own, because the page names teams and models and is not for clients. The same listener serves `GET /usage`, the operator's report of what every key used ([usage.md](usage.md)). See [decision 0014](decisions/0014-metrics-and-their-labels.md) for every metric and why the labels are what they are.

Useful queries:

| Question | PromQL |
|---|---|
| How many requests are answered? | `sum(rate(llm_gateway_requests_total{status=~"2.."}[1m])) / sum(rate(llm_gateway_requests_total[1m]))` |
| p99 latency | `histogram_quantile(0.99, sum by (le) (rate(llm_gateway_request_duration_seconds_bucket[1m])))` |
| Which provider is answering? | `sum by (provider) (rate(llm_gateway_requests_total{status="200"}[1m]))` |
| Is a provider failing? | `sum by (provider, outcome) (rate(llm_gateway_upstream_attempts_total[1m]))` (the outcome `slow` is a call that waited longer than the provider's `slow_after`, see [routing.md](routing.md#slow-calls)) |
| What does a team cost per hour? | `sum by (team) (rate(llm_gateway_cost_usd_total[5m])) * 3600` |
| Did a reload work? | `sum by (result) (increase(llm_gateway_config_reloads_total[5m]))`: anything but `ok` left the running configuration as it was, and the log says why ([configuration.md](configuration.md#changing-the-file-while-the-gateway-runs)) |
| Who is being refused? | `sum by (team, key, reason) (rate(llm_gateway_limited_total[1m]))`: `key` is the key whose own limit refused the request, and empty when the team's limit did |

The dashboard has panels for all of them: request rate by status, success rate, latency, time to first token, answers and fallbacks by provider, every try by outcome, breaker state and changes, tokens, spend by team, refusals by limit, configuration reloads by result, and whether the limit store is degraded.

## Traces

Each chat request is a trace, see [decision 0015](decisions/0015-traces-with-opentelemetry.md):

```
POST /v1/chat/completions            the request: team, alias, provider, tokens, cost, outcome
  limiter.admit                      the limit check: reserved tokens, allowed or not and why
  provider.call mock-openai          a try: outcome http_503, status error
  provider.call mock-openai          the retry
  provider.call mock-anthropic       the fallback that answered: outcome ok
```

A provider that was skipped, because its breaker is open, is an event on the request span (`provider skipped`, with the reason) since no call was made. A request that arrives with a `traceparent` joins that trace, and the providers receive a `traceparent` whose parent is the span of the try. No prompt, answer, header or key is ever in a span.

## Not verified

- Never run with a real OpenTelemetry Collector, Jaeger, a hosted backend or anything but Tempo, and never against a real LLM provider's own tracing. The OTLP/HTTP export is tested against a local receiver that decodes the protobuf, and the compose stack is checked end to end in CI.
- The dashboard and the compose stack were written without being able to run containers on the machine they were written on (the Docker daemon was off): the first real run of the stack was CI. The dashboard's queries are checked against the metrics the gateway really exposes by a test, but how the panels look was not seen by the author before the first run in CI.
- Trace volume: nothing here has run at a load where sampling matters, see the next milestone.
